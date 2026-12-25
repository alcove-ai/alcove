#!/usr/bin/env bash
# Self-test for scripts/check-migrations.sh, run in CI. Builds throwaway
# git repositories with hand-made migration sets and checks that the check
# accepts a clean set, a new migration on top of a tag, and (with
# ALLOW_NO_TAGS=1) a repo with no tags, and refuses an unparseable name, a
# duplicate number, an edit to a migration that exists in the latest
# release tag, a deletion of one, a rename of one, and a tag-less repo
# when ALLOW_NO_TAGS is not set.

set -uo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
check="$here/check-migrations.sh"
failures=0

newrepo() { # name
  local repo
  repo="$(mktemp -d)"
  mkdir -p "$repo/internal/bridge/migrations"
  git -C "$repo" init -q
  git -C "$repo" config user.email t@example.com
  git -C "$repo" config user.name t
  echo "$repo"
}

mig() { # repo file sql
  printf '%s\n' "${3:-SELECT 1;}" > "$1/internal/bridge/migrations/$2"
}

commit() { # repo
  git -C "$1" add -A
  git -C "$1" commit -qm "$2"
}

expect() { # name want(0=pass) repo
  local name="$1" want="$2" repo="$3" got out
  out="$("$check" "$repo" 2>&1)"
  got=$?
  if [ "$got" != "$want" ]; then
    echo "FAIL $name: check-migrations.sh exited $got, want $want"
    sed 's/^/    /' <<<"$out"
    failures=$(( failures + 1 ))
  else
    echo "ok   $name"
  fi
  rm -rf "$repo"
}

# The no-tag cases below need the skip; the default no-tag behavior is a
# failure and has its own case.
export ALLOW_NO_TAGS=1

# Clean set, no tags: passes.
r=$(newrepo)
mig "$r" 001_initial_schema.sql
mig "$r" 002_more.sql
commit "$r" clean
expect "clean set, no tags" 0 "$r"

# No tags and no ALLOW_NO_TAGS: fails in CI shape.
unset ALLOW_NO_TAGS
r=$(newrepo)
mig "$r" 001_initial_schema.sql
commit "$r" notags
expect "no tags without ALLOW_NO_TAGS" 1 "$r"
export ALLOW_NO_TAGS=1

# Unparseable name: fails.
r=$(newrepo)
mig "$r" 001_initial_schema.sql
mig "$r" bad_name.sql
commit "$r" bad
expect "unparseable name" 1 "$r"

# Duplicate number (different zero padding): fails.
r=$(newrepo)
mig "$r" 001_initial_schema.sql
mig "$r" 1_same_number.sql
commit "$r" dup
expect "duplicate number" 1 "$r"

# Tag exists; migration added after the tag: passes.
r=$(newrepo)
mig "$r" 001_initial_schema.sql
commit "$r" first
git -C "$r" tag v0.1.0
mig "$r" 002_new_after_tag.sql
commit "$r" second
expect "new migration after tag" 0 "$r"

# Tag exists; a tagged migration is edited: fails.
r=$(newrepo)
mig "$r" 001_initial_schema.sql
commit "$r" first
git -C "$r" tag v0.1.0
mig "$r" 001_initial_schema.sql "ALTER TABLE x;"
commit "$r" edit
expect "edit to tagged migration" 1 "$r"

# Tag exists; a tagged migration is deleted: fails.
r=$(newrepo)
mig "$r" 001_initial_schema.sql
commit "$r" first
git -C "$r" tag v0.1.0
rm "$r/internal/bridge/migrations/001_initial_schema.sql"
commit "$r" delete
expect "delete of tagged migration" 1 "$r"

# Tag exists; a tagged migration is renamed (git would report R100 without
# --no-renames and the check would miss it): fails.
r=$(newrepo)
mig "$r" 001_initial_schema.sql
commit "$r" first
git -C "$r" tag v0.1.0
git -C "$r" mv internal/bridge/migrations/001_initial_schema.sql internal/bridge/migrations/002_renamed.sql
commit "$r" rename
expect "rename of tagged migration" 1 "$r"

if [ "$failures" -ne 0 ]; then
  echo "$failures test(s) failed"
  exit 1
fi
echo "all migration check tests passed"
