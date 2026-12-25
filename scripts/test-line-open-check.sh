#!/usr/bin/env bash
# Self-test for .github/scripts/check-line-open.sh, run in CI. Builds a
# throwaway git repository (base commit plus a head commit) and drives the
# check with a stubbed GitHub API (GH_API) and LINE_MAIN_SHA, so no real
# repository is touched. The stub serves the shapes the real API serves:
# statuses and reviews as plain arrays with pagination, the pull request
# as an object with its head. Cases: line open with and without a
# migration, production behind, a missing or forged status (a forged one
# alongside the real one), the line-fix exception (right reviewer, right
# tag, whole-line tag match, after the recorded stop, on the pull
# request's current head) and each way it fails, a status that only
# exists on page two, and API errors failing closed.

set -uo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
check="$(cd "$here/.." && pwd)/.github/scripts/check-line-open.sh"
failures=0

# fake_gh serves canned JSON from $LINE_FIXTURES; fake_gh_dead fails every
# call to prove the check fails closed.
fake_gh="$here/.line-open-fake-gh.$$"
cat > "$fake_gh" <<'STUB'
#!/usr/bin/env bash
path="${1%%\?*}"
page="$(printf '%s' "$1" | sed -n 's/.*page=\([0-9]*\).*/\1/p')"
case "$path" in
  *"/statuses")
    # Per-page fixtures prove the check reads past page one; without one
    # the single fixture answers every page and its length ends the loop.
    if [ -f "$LINE_FIXTURES/statuses_p$page.json" ]; then
      cat "$LINE_FIXTURES/statuses_p$page.json"
    else
      cat "$LINE_FIXTURES/statuses.json"
    fi ;;
  *"/reviews")
    if [ -f "$LINE_FIXTURES/reviews_p$page.json" ]; then
      cat "$LINE_FIXTURES/reviews_p$page.json"
    else
      cat "$LINE_FIXTURES/reviews.json"
    fi ;;
  *"/pulls"*) cat "$LINE_FIXTURES/pull.json" ;;
  *) echo "unexpected api path: $1" >&2; exit 3 ;;
esac
STUB
fake_gh_dead="$here/.line-open-dead-gh.$$"
cat > "$fake_gh_dead" <<'STUB'
#!/usr/bin/env bash
echo "api down" >&2
exit 3
STUB
chmod +x "$fake_gh" "$fake_gh_dead"
trap 'rm -f "$fake_gh" "$fake_gh_dead"' EXIT

newrepo() { # adds_migration(0/1)
  local repo
  repo="$(mktemp -d)"
  git -C "$repo" init -q -b main
  git -C "$repo" config user.email t@example.com
  git -C "$repo" config user.name t
  git -C "$repo" remote add origin "$repo"
  mkdir -p "$repo/internal/bridge/migrations"
  printf 'SELECT 1;\n' > "$repo/internal/bridge/migrations/001_initial_schema.sql"
  printf 'readme\n' > "$repo/README.md"
  git -C "$repo" add -A
  git -C "$repo" commit -qm base
  local base
  base="$(git -C "$repo" rev-parse HEAD)"
  if [ "$1" = 1 ]; then
    printf 'SELECT 2;\n' > "$repo/internal/bridge/migrations/046_new.sql"
  else
    printf 'more\n' >> "$repo/README.md"
  fi
  git -C "$repo" add -A
  git -C "$repo" commit -qm head
  echo "$repo $base"
}

status_entry() { # state description time context [creator]
  printf '{"state":"%s","description":"%s","updated_at":"%s","context":"%s","creator":{"login":"%s"}}' \
    "$1" "$2" "$3" "$4" "${5:-hosted-pulp-bot}"
}

setup_fx() { # head_sha — creates fixture dir; echoes it
  local fx
  fx="$(mktemp -d)"
  printf '{"number":7,"head":{"sha":"%s"}}' "$1" > "$fx/pull.json"
  printf '[]' > "$fx/reviews.json"
  echo "$fx"
}

run_case() { # name want(0=pass) repo base fixture_dir
  local name="$1" want="$2" repo="$3" base="$4" fx="$5" head got out
  head="$(git -C "$repo" rev-parse HEAD)"
  got=0
  out="$(cd "$repo" && \
    GITHUB_REPOSITORY=alcove-ai/alcove \
    MG_HEAD_SHA="$head" \
    MG_BASE_SHA="$base" \
    MG_PR=7 \
    LINE_MAIN_SHA="$base" \
    GH_API="$fake_gh" \
    LINE_FIXTURES="$fx" \
    LINE_WAIT_SECONDS=0 \
    bash "$check" 2>&1)" || got=$?
  if [ "$got" != "$want" ]; then
    echo "FAIL $name: check-line-open.sh exited $got, want $want"
    sed 's/^/    /' <<<"$out"
    failures=$(( failures + 1 ))
  else
    echo "ok   $name"
  fi
  rm -rf "$repo" "$fx"
}

statuses_json() { # entries... — joins arguments into a statuses array
  printf '[%s]' "$(IFS=,; printf '%s' "$*")"
}

STOP_DESC="stopped at v0.63.6 on abc1234 since 2026-12-25T10:00:00Z"

# 1. Line open, no migration in the change: passes.
read r base < <(newrepo 0)
fx="$(setup_fx "$(git -C "$r" rev-parse HEAD)")"
statuses_json "$(status_entry success open 2026-12-25T10:00:00Z alcove-line)" > "$fx/statuses.json"
run_case "line open, no migration" 0 "$r" "$base" "$fx"

# 2. Line open, change adds a migration, production current: passes.
read r base < <(newrepo 1)
fx="$(setup_fx "$(git -C "$r" rev-parse HEAD)")"
statuses_json \
  "$(status_entry success open 2026-12-25T10:00:00Z alcove-line)" \
  "$(status_entry success "production at v0.63.5" 2026-12-25T10:00:00Z alcove-production)" \
  > "$fx/statuses.json"
run_case "line open, migration, production current" 0 "$r" "$base" "$fx"

# 3. Line open, change adds a migration, production behind: fails.
read r base < <(newrepo 1)
fx="$(setup_fx "$(git -C "$r" rev-parse HEAD)")"
statuses_json \
  "$(status_entry success open 2026-12-25T10:00:00Z alcove-line)" \
  "$(status_entry failure "behind: production v0.63.4, newest v0.63.5" 2026-12-25T10:00:00Z alcove-production)" \
  > "$fx/statuses.json"
run_case "line open, migration, production behind" 1 "$r" "$base" "$fx"

# 4. Line open, change adds a migration, no production status: fails.
read r base < <(newrepo 1)
fx="$(setup_fx "$(git -C "$r" rev-parse HEAD)")"
statuses_json "$(status_entry success open 2026-12-25T10:00:00Z alcove-line)" > "$fx/statuses.json"
run_case "line open, migration, no production status" 1 "$r" "$base" "$fx"

# 5. Line open status posted by someone else only: fails.
read r base < <(newrepo 0)
fx="$(setup_fx "$(git -C "$r" rev-parse HEAD)")"
statuses_json "$(status_entry success open 2026-12-25T10:00:00Z alcove-line someone-else)" > "$fx/statuses.json"
run_case "line status from wrong creator only" 1 "$r" "$base" "$fx"

# 6. A forged open status from someone else sits next to the promoter's
# stopped one: the promoter's wins, the forged one is ignored.
read r base < <(newrepo 0)
head="$(git -C "$r" rev-parse HEAD)"
fx="$(setup_fx "$head")"
statuses_json \
  "$(status_entry success open 2026-12-25T10:05:00Z alcove-line someone-else)" \
  "$(status_entry failure "$STOP_DESC" 2026-12-25T10:00:00Z alcove-line)" \
  > "$fx/statuses.json"
printf '[{"user":{"login":"hosted-pulp-bot"},"state":"APPROVED","submitted_at":"2026-12-25T11:00:00Z","commit_id":"%s","body":"line-fix: v0.63.6"}]' "$head" > "$fx/reviews.json"
run_case "forged status ignored next to the promoter's" 0 "$r" "$base" "$fx"

# 7. No alcove-line status at all: fails.
read r base < <(newrepo 0)
fx="$(setup_fx "$(git -C "$r" rev-parse HEAD)")"
printf '[]' > "$fx/statuses.json"
run_case "no line status" 1 "$r" "$base" "$fx"

# 8. The line status only exists on page two: the check reads past page one.
read r base < <(newrepo 0)
fx="$(setup_fx "$(git -C "$r" rev-parse HEAD)")"
page1="["
for i in $(seq 1 100); do
  page1="$page1$(status_entry success "noise $i" 2026-12-25T09:00:00Z "noise-$i"),"
done
page1="${page1%,}]"
printf '%s' "$page1" > "$fx/statuses_p1.json"
printf '[%s]' "$(status_entry success open 2026-12-25T10:00:00Z alcove-line)" > "$fx/statuses_p2.json"
run_case "line status on page two" 0 "$r" "$base" "$fx"

# 9. Line stopped, valid line-fix on the pull request's head: passes.
read r base < <(newrepo 0)
head="$(git -C "$r" rev-parse HEAD)"
fx="$(setup_fx "$head")"
statuses_json "$(status_entry failure "$STOP_DESC" 2026-12-25T10:00:00Z alcove-line)" > "$fx/statuses.json"
printf '[{"user":{"login":"hosted-pulp-bot"},"state":"APPROVED","submitted_at":"2026-12-25T11:00:00Z","commit_id":"%s","body":"line-fix: v0.63.6"}]' "$head" > "$fx/reviews.json"
run_case "line stopped, valid line-fix" 0 "$r" "$base" "$fx"

# 10. Line stopped, no reviews: fails.
read r base < <(newrepo 0)
fx="$(setup_fx "$(git -C "$r" rev-parse HEAD)")"
statuses_json "$(status_entry failure "$STOP_DESC" 2026-12-25T10:00:00Z alcove-line)" > "$fx/statuses.json"
run_case "line stopped, no reviews" 1 "$r" "$base" "$fx"

# 11. Line stopped, line-fix by the wrong reviewer: fails.
read r base < <(newrepo 0)
head="$(git -C "$r" rev-parse HEAD)"
fx="$(setup_fx "$head")"
statuses_json "$(status_entry failure "$STOP_DESC" 2026-12-25T10:00:00Z alcove-line)" > "$fx/statuses.json"
printf '[{"user":{"login":"someone-else"},"state":"APPROVED","submitted_at":"2026-12-25T11:00:00Z","commit_id":"%s","body":"line-fix: v0.63.6"}]' "$head" > "$fx/reviews.json"
run_case "line-fix from wrong reviewer" 1 "$r" "$base" "$fx"

# 12. Line stopped, line-fix names the wrong tag: fails. Also the prefix
# trap: a stopped v0.63.60 must not be opened by "line-fix: v0.63.6".
read r base < <(newrepo 0)
head="$(git -C "$r" rev-parse HEAD)"
fx="$(setup_fx "$head")"
statuses_json "$(status_entry failure "stopped at v0.63.60 on abc1234 since 2026-12-25T10:00:00Z" 2026-12-25T10:00:00Z alcove-line)" > "$fx/statuses.json"
printf '[{"user":{"login":"hosted-pulp-bot"},"state":"APPROVED","submitted_at":"2026-12-25T11:00:00Z","commit_id":"%s","body":"line-fix: v0.63.6"}]' "$head" > "$fx/reviews.json"
run_case "line-fix prefix must not match longer tag" 1 "$r" "$base" "$fx"

# 13. Line stopped, line-fix submitted before the recorded stop: fails.
read r base < <(newrepo 0)
head="$(git -C "$r" rev-parse HEAD)"
fx="$(setup_fx "$head")"
statuses_json "$(status_entry failure "$STOP_DESC" 2026-12-25T10:00:00Z alcove-line)" > "$fx/statuses.json"
printf '[{"user":{"login":"hosted-pulp-bot"},"state":"APPROVED","submitted_at":"2026-12-25T09:00:00Z","commit_id":"%s","body":"line-fix: v0.63.6"}]' "$head" > "$fx/reviews.json"
run_case "line-fix older than the stop" 1 "$r" "$base" "$fx"

# 14. Line stopped with no recorded stop time: a line-fix cannot be
# proven newer than the stop, so it fails closed.
read r base < <(newrepo 0)
head="$(git -C "$r" rev-parse HEAD)"
fx="$(setup_fx "$head")"
statuses_json "$(status_entry failure "stopped at v0.63.6 on abc1234" 2026-12-25T10:00:00Z alcove-line)" > "$fx/statuses.json"
printf '[{"user":{"login":"hosted-pulp-bot"},"state":"APPROVED","submitted_at":"2026-12-25T11:00:00Z","commit_id":"%s","body":"line-fix: v0.63.6"}]' "$head" > "$fx/reviews.json"
run_case "line stopped without a stop time" 1 "$r" "$base" "$fx"

# 15. Line stopped, line-fix left on an older commit of the pull request
# while its head has moved on: fails. The approval must name the current
# head, not the queued merge commit and not a stale sha.
read r base < <(newrepo 0)
head="$(git -C "$r" rev-parse HEAD)"
fx="$(setup_fx "$head")"
statuses_json "$(status_entry failure "$STOP_DESC" 2026-12-25T10:00:00Z alcove-line)" > "$fx/statuses.json"
printf '[{"user":{"login":"hosted-pulp-bot"},"state":"APPROVED","submitted_at":"2026-12-25T11:00:00Z","commit_id":"%s","body":"line-fix: v0.63.6"}]' "$base" > "$fx/reviews.json"
run_case "line-fix on a stale commit" 1 "$r" "$base" "$fx"

# 16. API down: fails closed.
read r base < <(newrepo 0)
fx="$(setup_fx "$(git -C "$r" rev-parse HEAD)")"
statuses_json "$(status_entry success open 2026-12-25T10:00:00Z alcove-line)" > "$fx/statuses.json"
got=0
out="$(cd "$r" && \
  GITHUB_REPOSITORY=alcove-ai/alcove \
  MG_HEAD_SHA="$(git -C "$r" rev-parse HEAD)" \
  MG_BASE_SHA="$base" \
  MG_PR=7 \
  LINE_MAIN_SHA="$base" \
  GH_API="$fake_gh_dead" \
  LINE_WAIT_SECONDS=0 \
  bash "$check" 2>&1)" || got=$?
if [ "$got" != 1 ]; then
  echo "FAIL api down: check-line-open.sh exited $got, want 1"
  sed 's/^/    /' <<<"$out"
  failures=$(( failures + 1 ))
else
  echo "ok   api down fails closed"
fi
rm -rf "$r" "$fx"

if [ "$failures" -ne 0 ]; then
  echo "$failures test(s) failed"
  exit 1
fi
echo "all line check tests passed"
