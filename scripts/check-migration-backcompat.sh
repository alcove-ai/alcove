#!/usr/bin/env bash
# CI check for the backward direction of database migrations: the last
# release's bridge must keep working on the new schema, because that is
# what a rollback, or a rollout with both versions running, needs.
#
# Runs the upgrade check first (scripts/check-migration-upgrade.sh brings
# the database to HEAD's migration state), then:
#
#   4. build the latest release tag's bridge binary,
#   5. start it against the migrated database — it runs its own Migrate
#      on startup, which must be a clean no-op on the newer schema,
#   6. wait for it to become healthy, then do a basic read (sign in and
#      fetch /api/v1/auth/me) and a basic write (create a personal API
#      token and see it in the list) through its API.
#
# Requires the same things as the upgrade check plus a reachable NATS via
# MIGRATION_COMPAT_HAIL_URL (the bridge refuses to start without hail)
# and a release tag; there is no last release to test against without one.
#
# Usage: scripts/check-migration-backcompat.sh [repo-dir]

set -uo pipefail

root="${1:-$(cd "$(dirname "$0")/.." && pwd)}"

fail() {
  echo "FAIL $*"
  exit 1
}

[ -n "${MIGRATION_COMPAT_DSN:-}" ] \
  || fail "MIGRATION_COMPAT_DSN is not set; point it at a throwaway PostgreSQL"
hail="${MIGRATION_COMPAT_HAIL_URL:-nats://localhost:4222}"

tag_list="$(git -C "$root" tag --list 'v*' 2>/dev/null)" || fail "git tag --list failed"
tag="$(sort -V <<<"$tag_list" | tail -n 1)"
[ -n "$tag" ] || fail "no release tags found; there is no last release to test against"

# Steps 1-3: bring the database to HEAD's migration state.
"$root/scripts/check-migration-upgrade.sh" "$root" || fail "upgrade check failed"

# Step 4: build the last release's bridge. A separate worktree, so the
# checkout HEAD stays what CI is testing.
old="$(mktemp -d)"
git -C "$root" worktree add --quiet --detach "$old" "$tag" \
  || fail "cannot check out $tag"
echo "ok   building bridge from $tag"
if ! (cd "$old" && go build -o "$old/bin/bridge-old" ./cmd/bridge); then
  git -C "$root" worktree remove --force "$old"
  fail "building the $tag bridge failed"
fi

# Step 5: start it against the migrated database. AUTH_BACKEND=postgres
# makes the bridge seed its default admin user (admin/admin) into the
# database on first start, so the read and write below go through the
# real schema — that is the point: the last release's code writing to
# HEAD's tables. RUNTIME=podman is lazy: it initializes nothing until a
# session is dispatched, and this check never dispatches one.
port=18080
log="$old/bridge-old.log"
ALCOVE_DATABASE_ENCRYPTION_KEY=ci-migration-backcompat-not-secret \
LEDGER_DATABASE_URL="$MIGRATION_COMPAT_DSN" \
HAIL_URL="$hail" \
AUTH_BACKEND=postgres \
RUNTIME=podman \
BRIDGE_PORT="$port" \
"$old/bin/bridge-old" >"$log" 2>&1 &
old_pid=$!

cleanup() {
  kill "$old_pid" 2>/dev/null
  wait "$old_pid" 2>/dev/null
  git -C "$root" worktree remove --force "$old" 2>/dev/null
}
trap cleanup EXIT

# Step 6: healthy, then a basic read and write through its API.
base="http://127.0.0.1:$port"
healthy=0
for _ in $(seq 1 30); do
  if curl -sf "$base/api/v1/health" >/dev/null 2>&1; then
    healthy=1
    break
  fi
  sleep 2
done
if [ "$healthy" != 1 ]; then
  echo "--- bridge log ---"
  cat "$log"
  fail "the $tag bridge did not become healthy on HEAD's schema"
fi
echo "ok   $tag bridge is healthy on HEAD's schema"

token="$(curl -sf -X POST "$base/api/v1/auth/login" \
  -H 'Content-Type: application/json' \
  -d '{"username":"admin","password":"admin"}' \
  | python3 -c 'import json,sys; print(json.load(sys.stdin).get("token",""))')" \
  || fail "signing in to the $tag bridge failed"
[ -n "$token" ] || fail "the $tag bridge returned no token on sign-in"
echo "ok   signed in to the $tag bridge"

me="$(curl -sf -H "Authorization: Bearer $token" "$base/api/v1/auth/me")" \
  || fail "reading /api/v1/auth/me from the $tag bridge failed"
grep -q '"username"' <<<"$me" \
  || fail "unexpected /api/v1/auth/me response from the $tag bridge: $me"
echo "ok   read /api/v1/auth/me from the $tag bridge"

create="$(curl -sf -X POST "$base/api/v1/auth/api-tokens" \
  -H "Authorization: Bearer $token" -H 'Content-Type: application/json' \
  -d '{"name":"migration-backcompat"}')" \
  || fail "creating an API token through the $tag bridge failed"
list="$(curl -sf -H "Authorization: Bearer $token" "$base/api/v1/auth/api-tokens")" \
  || fail "listing API tokens through the $tag bridge failed"
grep -q 'migration-backcompat' <<<"$list" \
  || fail "the token written through the $tag bridge is not in the list: $list"
echo "ok   wrote and read back an API token through the $tag bridge"

echo "ok   $tag keeps working on HEAD's schema"
