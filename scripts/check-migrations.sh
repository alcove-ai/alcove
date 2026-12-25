#!/usr/bin/env bash
# CI check for database migrations (internal/bridge/migrations).
#
# Refuses:
#   - unparseable names (must be <number>_<description>.sql; the number
#     must parse the way the Go runner's parseVersion parses it),
#   - two files with the same number (the runner silently skipped the
#     second one before validateMigrations made it a hard error),
#   - any change to a migration file that exists in the latest release
#     tag: a released migration has already run in staging or production,
#     there is no rollback, and a fix must add a new migration instead.
#     --no-renames so a rename is seen as delete plus add; the delete of
#     the released name fails the check instead of slipping through.
#
# A git command that fails is a failure, not a clean result, and in CI a
# repository with no release tags is a failure too: this repository always
# has them. Self-tests set ALLOW_NO_TAGS=1 to exercise the no-tag path.
#
# Usage: scripts/check-migrations.sh [repo-dir]
# The repo dir defaults to the script's repository root and must be a git
# repository containing internal/bridge/migrations/.

set -uo pipefail

root="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
migdir="$root/internal/bridge/migrations"

fail() {
  echo "FAIL $*"
  exit 1
}

[ -d "$migdir" ] || fail "migrations directory not found: $migdir"
cd "$root" || fail "cannot cd to $root"

failures=0

# 1. Every name parses, and no number appears twice.
declare -A seen
for f in "$migdir"/*.sql; do
  name="$(basename "$f")"
  if ! [[ "$name" =~ ^[0-9]+_.+\.sql$ ]]; then
    echo "FAIL unparseable migration name: $name (want <number>_<description>.sql)"
    failures=$(( failures + 1 ))
    continue
  fi
  # 10# keeps leading zeros from being read as octal; the result matches
  # Go's strconv.Atoi on the same prefix.
  num=$(( 10#${name%%_*} ))
  if [ -n "${seen[$num]:-}" ]; then
    echo "FAIL duplicate migration number $num: ${seen[$num]} and $name"
    failures=$(( failures + 1 ))
  else
    seen[$num]="$name"
  fi
done

# 2. No change to a migration file that exists in the latest release tag.
tag_list="$(git tag --list 'v*' 2>/dev/null)" || fail "git tag --list failed"
tag="$(sort -V <<<"$tag_list" | tail -n 1)"
if [ -z "$tag" ]; then
  if [ "${ALLOW_NO_TAGS:-}" = "1" ]; then
    echo "ok   no release tags; tag edit check skipped (ALLOW_NO_TAGS)"
  else
    fail "no release tags found; cannot run the tag edit check"
  fi
else
  changed="$(git diff --no-renames --name-status "$tag" HEAD -- internal/bridge/migrations/ 2>/dev/null)" \
    || fail "git diff against $tag failed"
  if [ -n "$changed" ]; then
    while IFS=$'\t' read -r status file; do
      if git cat-file -e "$tag:$file" 2>/dev/null; then
        echo "FAIL migration $file exists in $tag and is changed ($status); add a new migration instead"
        failures=$(( failures + 1 ))
      fi
    done < <(printf '%s\n' "$changed")
  fi
fi

if [ "$failures" -ne 0 ]; then
  echo "$failures migration check failure(s)"
  exit 1
fi

echo "ok   migrations: names parse, numbers unique, released files unchanged (tag: ${tag:-none})"
