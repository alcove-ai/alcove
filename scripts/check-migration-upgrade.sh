#!/usr/bin/env bash
# CI check for the upgrade direction of database migrations.
#
# A release never migrates an empty database: the old pod keeps serving
# while the new one starts, so the new runner always finds a schema the
# previous release made. This check reproduces that shape instead of
# asserting it:
#
#   1. apply every migration that exists in the latest release tag to a
#      database, recording schema_migrations rows the way the Go runner
#      does (each migration in one transaction, version recorded with it),
#   2. run the new code's Migrate against that same database and expect
#      it to bring the state forward without error,
#   3. expect the final schema_migrations to hold exactly HEAD's
#      migration set (asserted by the Go test this script runs).
#
# The opposite direction — the last release's bridge running against the
# new schema — is scripts/check-migration-backcompat.sh.
#
# Requires a reachable PostgreSQL via MIGRATION_COMPAT_DSN and psql on
# PATH; fails with a message when either is missing. A repository with
# no release tags fails, unless ALLOW_NO_TAGS=1 (then step 1 applies
# nothing and Migrate runs on an empty database).
#
# Usage: scripts/check-migration-upgrade.sh [repo-dir]

set -uo pipefail

root="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
migdir="$root/internal/bridge/migrations"

fail() {
  echo "FAIL $*"
  exit 1
}

[ -d "$migdir" ] || fail "migrations directory not found: $migdir"
cd "$root" || fail "cannot cd to $root"

dsn="${MIGRATION_COMPAT_DSN:-}"
[ -n "$dsn" ] || fail "MIGRATION_COMPAT_DSN is not set; point it at a throwaway PostgreSQL"
command -v psql >/dev/null 2>&1 || fail "psql not found on PATH"

# The Go test reads the same variable.
export MIGRATION_COMPAT_DSN="$dsn"

# Find the latest release tag the way check-migrations.sh does.
tag_list="$(git tag --list 'v*' 2>/dev/null)" || fail "git tag --list failed"
tag="$(sort -V <<<"$tag_list" | tail -n 1)"
if [ -z "$tag" ]; then
  if [ "${ALLOW_NO_TAGS:-}" = "1" ]; then
    echo "ok   no release tags; starting Migrate on an empty database (ALLOW_NO_TAGS)"
  else
    fail "no release tags found; cannot build the previous migration state"
  fi
fi

# The runner's bookkeeping table, created the same way Migrate creates it,
# so the new code sees the state exactly as a previous release left it.
psql "$dsn" -q --no-psqlrc -v ON_ERROR_STOP=1 \
  -c 'CREATE TABLE IF NOT EXISTS schema_migrations (
        version    INT PRIMARY KEY,
        applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
      )' || fail "cannot create schema_migrations on the test database"

if [ -n "$tag" ]; then
  # Apply the tag's migrations in filename order (the numeric prefix makes
  # that numeric order), each in one transaction with its version recorded
  # after it, mirroring Migrate's apply loop. Migration files in this
  # repository carry no BEGIN/COMMIT of their own, so wrapping is safe;
  # a future migration that needs CONCURRENTLY (which cannot run inside a
  # transaction) has to be written as multiple statements and this check
  # will need updating alongside it.
  applied=0
  while IFS= read -r full; do
    [ -n "$full" ] || continue
    name="${full##*/}"
    num=$(( 10#${name%%_*} ))
    tmp="$(mktemp)"
    sql="$(git show "$tag:$full")" || fail "cannot read $name from $tag"
    {
      echo 'BEGIN;'
      printf '%s\n' "$sql"
      echo "INSERT INTO schema_migrations (version) VALUES ($num);"
      echo 'COMMIT;'
    } > "$tmp"
    psql "$dsn" -q --no-psqlrc -v ON_ERROR_STOP=1 -f "$tmp" \
      || fail "applying $name from $tag to the test database failed"
    rm -f "$tmp"
    applied=$(( applied + 1 ))
    echo "ok   applied from $tag: $name"
  done < <(git ls-tree --name-only "$tag" -- internal/bridge/migrations/ \
           | sed 's|.*/||' | grep -E '^[0-9]+_.+\.sql$' | sort)
  [ "$applied" -gt 0 ] || fail "no migration files found in $tag"
  echo "ok   previous state: $applied migration(s) from $tag applied"
fi

# Now start the new code against that state: the test calls Migrate on the
# same database and asserts the final schema_migrations matches HEAD's
# embedded migration set.
if ! go test ./internal/bridge -run '^TestMigrateAgainstPreviousReleaseState$' -count=1; then
  fail "new code's Migrate did not accept the previous migration state"
fi

echo "ok   new code migrates the previous state forward to HEAD's set"
