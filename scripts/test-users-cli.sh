#!/bin/bash
# test-users-cli.sh — End-to-end test of the `alcove users` CLI command group.
#
# The whole proof goes through the CLI itself (alcove users list/create/
# inspect/reset-password/set-admin/delete, plus teams, credentials and
# schedules commands), authenticating with ALCOVE_USERNAME/ALCOVE_PASSWORD
# environment variables the way the CLI is configured in CI. Raw psql/curl
# appear only as helpers for what no CLI command can express: inserting
# session and schedule rows (schedules are YAML-only and sessions need a
# dispatched container otherwise).
#
# Verifies that:
#   - A throwaway user goes through the full lifecycle: created (password
#     written to a 0600 file, never printed), inspected, password reset
#     (old password stops working, new one works), promoted to admin and
#     back, deleted.
#   - Delete is refused for your own account (client-side refusal).
#   - Delete is refused while the user's personal team has a running
#     session, and the refusal names the session (server-side 409).
#   - The sole admin cannot demote themselves (the server refuses changing
#     your own admin status before the last-admin check is reached; the
#     last-admin 409 itself is covered by the Go test) and cannot delete
#     their own account. The CLI's delete of the last admin is guarded
#     client-side before any API call; a second throwaway admin is used to
#     reach the one-admin state safely.
#   - The deleted user's personal team and its schedule are gone, but the
#     session history stays and an admin can still read the sessions and
#     the transcript with `alcove status` / `alcove logs`.
#   - A shared team (with the deleted user and another user as members)
#     and its schedule are identical before and after the delete.
#
# Prerequisites (same as test-users-admin.sh):
#   - Bridge running at BRIDGE_URL (default http://localhost:8080)
#   - AUTH_BACKEND=postgres, ADMIN_PASSWORD set in the environment
#   - The Ledger database reachable at DB_DSN
#     (default postgres://alcove:alcove@localhost:5432/alcove?sslmode=disable)
#   - The alcove CLI built at bin/alcove (override with ALCOVE_CLI)
#
# Usage:
#   ADMIN_PASSWORD=<pw> ./scripts/test-users-cli.sh

set -uo pipefail

BRIDGE_URL="${BRIDGE_URL:-http://localhost:8080}"
DB_DSN="${DB_DSN:-postgres://alcove:alcove@localhost:5432/alcove?sslmode=disable}"
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
ALCOVE_CLI="${ALCOVE_CLI:-$SCRIPT_DIR/../bin/alcove}"
PASS=0
FAIL=0

# No secret ever lands in the log: generated passwords go only into files
# created 0600 inside a private directory (the CLI itself creates its
# --password-out files with O_EXCL and mode 0600).
umask 077
SECDIR="$(mktemp -d "${TMPDIR:-/tmp}/alcove-users-cli.XXXXXX")"
cleanup() { rm -rf "$SECDIR"; }
trap cleanup EXIT

log() { echo ">>> $*"; }
pass() { echo "  PASS: $*"; PASS=$((PASS+1)); }
fail() { echo "  FAIL: $*"; FAIL=$((FAIL+1)); }

# jq() pulls a value out of JSON on stdin (python3, like the sibling scripts).
jq() { python3 -c "import json,sys; d=json.load(sys.stdin); print(d$1)"; }

psqlq() { psql "$DB_DSN" -tAqc "$1"; }

# Run the CLI as a user. The password comes from the environment (never an
# argument, never echoed); stderr is kept for assertions, stdout for JSON.
#   run_as <username> <password> <args...>
run_as() {
  local user="$1" password="$2"; shift 2
  ALCOVE_SERVER="$BRIDGE_URL" \
  ALCOVE_USERNAME="$user" \
  ALCOVE_PASSWORD="$password" \
    "$ALCOVE_CLI" "$@"
}

log "Setting up..."

command -v psql > /dev/null || { echo "FATAL: psql is not available"; exit 1; }
command -v python3 > /dev/null || { echo "FATAL: python3 is not available"; exit 1; }
[ -x "$ALCOVE_CLI" ] || { echo "FATAL: alcove CLI not found at $ALCOVE_CLI (build with: make build)"; exit 1; }
[ -n "${ADMIN_PASSWORD:-}" ] || { echo "FATAL: ADMIN_PASSWORD is not set"; exit 1; }

# The admin password comes from the environment like in every sibling suite.
as_admin() { run_as admin "$ADMIN_PASSWORD" "$@"; }

# listed() greps a user list; the listing is captured first so grep -q
# cannot SIGPIPE the CLI under pipefail.
listed() {
  local out
  out="$(as_admin users list --output json 2>/dev/null)" || true
  printf '%s' "$out" | grep -q "\"$1\""
}

# The CLI must be able to talk to the Bridge at all.
if as_admin users list --output json > /dev/null 2>&1; then
  pass "CLI reaches the Bridge and lists users as admin"
else
  echo "FATAL: the CLI cannot list users as admin"
  exit 1
fi

# Unique names so reruns do not collide.
USER_A="cli-a-$$"
USER_B="cli-b-$$"
TEAM_SHARED="cli-shared-$$"
A_PASS_FILE="$SECDIR/a.pass"
A_PASS2_FILE="$SECDIR/a2.pass"
B_PASS_FILE="$SECDIR/b.pass"

# --- Test: create (password goes only to a 0600 file) ---
log "Test: users create writes the password only to a 0600 file"

if as_admin users create "$USER_A" --password-out "$A_PASS_FILE" 2>"$SECDIR/a-create.err"; then
  pass "Created $USER_A"
else
  echo "FATAL: could not create $USER_A: $(cat "$SECDIR/a-create.err")"
  exit 1
fi
if [ -s "$A_PASS_FILE" ]; then
  pass "Password file is non-empty"
else
  echo "FATAL: password file is empty"
  exit 1
fi
A_PASS="$(cat "$A_PASS_FILE")"
FILEMODE="$(stat -c '%a' "$A_PASS_FILE")"
if [ "$FILEMODE" = "600" ]; then
  pass "Password file has mode 0600"
else
  fail "Password file has mode $FILEMODE (expected 600)"
fi

if as_admin users create "$USER_B" --password-out "$B_PASS_FILE" 2>/dev/null; then
  pass "Created $USER_B"
else
  echo "FATAL: could not create $USER_B"
  exit 1
fi
B_PASS="$(cat "$B_PASS_FILE")"

# --- Test: list shows the new users ---
log "Test: users list shows the new users"

USERS_JSON="$(as_admin users list --output json 2>/dev/null)" || true
if printf '%s' "$USERS_JSON" | grep -q "\"$USER_A\""; then
  pass "users list shows $USER_A"
else
  fail "users list does not show $USER_A"
fi
A_IS_ADMIN="$(printf '%s' "$USERS_JSON" | python3 -c "
import json,sys
users=json.load(sys.stdin)['users']
print(next((u['is_admin'] for u in users if u['username']=='$USER_A'), 'missing'))")"
if [ "$A_IS_ADMIN" = "False" ]; then
  pass "$USER_A is not an admin yet"
else
  fail "$USER_A is_admin is '$A_IS_ADMIN' (expected False)"
fi

# --- Test: inspect shows an empty new user ---
log "Test: users inspect on the fresh user"

INSPECT_JSON="$(as_admin users inspect "$USER_A" --output json 2>/dev/null)" \
  && pass "users inspect works on $USER_A" \
  || fail "users inspect failed on $USER_A"
# A fresh user owns nothing yet: the sessions field is null or an empty
# list depending on how the JSON was built; both mean "no sessions".
FRESH_SESSIONS="$(printf '%s' "$INSPECT_JSON" | python3 -c "
import json,sys
d=json.load(sys.stdin)
sessions=d.get('sessions')
print(len(sessions) if sessions else 0)")"
if [ "$FRESH_SESSIONS" = "0" ]; then
  pass "users inspect shows no sessions yet"
else
  fail "users inspect shows $FRESH_SESSIONS sessions on a fresh user"
fi

# --- Test: the new user can use the CLI against their personal team ---
log "Test: the throwaway user works via the CLI"

A_TEAMS="$(run_as "$USER_A" "$A_PASS" teams list --output json 2>/dev/null)" \
  && pass "$USER_A can log in and list their teams" \
  || fail "$USER_A cannot log in via the CLI"
PTA_ID="$(printf '%s' "$A_TEAMS" | python3 -c "
import json,sys
teams=json.load(sys.stdin)['teams']
print(next((t['id'] for t in teams if t['is_personal']), ''))")"
PTA_NAME="$(printf '%s' "$A_TEAMS" | python3 -c "
import json,sys
teams=json.load(sys.stdin)['teams']
print(next((t['name'] for t in teams if t['is_personal']), ''))")"
if [ -n "$PTA_ID" ]; then
  pass "Personal team found: $PTA_NAME"
else
  echo "FATAL: no personal team for $USER_A"
  exit 1
fi

# --- Test: the throwaway user owns a credential on the personal team ---
log "Test: the throwaway user creates a team credential via the CLI"

# The value is a fixed dummy string, not a real secret, so nothing sensitive
# can leak through the command line or the logs.
if run_as "$USER_A" "$A_PASS" credentials create \
    --team "$PTA_ID" --name "cli-cred-$USER_A" --secret "dummy-value-not-a-secret" \
    >/dev/null 2>&1; then
  pass "Credential created on the personal team"
else
  fail "Credential creation failed"
fi
CRED_COUNT="$(run_as "$USER_A" "$A_PASS" credentials list --team "$PTA_ID" --output json 2>/dev/null | jq "['count']")"
if [ "$CRED_COUNT" = "1" ]; then
  pass "credentials list shows 1 credential"
else
  fail "credentials list count is '$CRED_COUNT' (expected 1)"
fi

# --- Setup: a schedule on the personal team and a shared team with a schedule ---
log "Setup: schedules and the shared team"

# Schedules are YAML-only: no CLI or API command can create one, so this
# helper inserts the row directly, like test-users-admin.sh does for sessions.
SCHED_PERSONAL="$(psqlq "INSERT INTO schedules (id, name, cron, prompt, provider, scope_preset, team_id, enabled)
  VALUES (gen_random_uuid(), 'cli-personal-$USER_A', '0 3 * * *', 'cli users test', '', '', '$PTA_ID', true)
  RETURNING id")"
[ -n "$SCHED_PERSONAL" ] || { echo "FATAL: could not insert the personal-team schedule"; exit 1; }
echo "  Personal-team schedule: $SCHED_PERSONAL"

# A second team shared between the throwaway user and another user.
SHARED_JSON="$(as_admin teams create "$TEAM_SHARED" --output json 2>/dev/null)" \
  || { echo "FATAL: could not create the shared team"; exit 1; }
SHARED_ID="$(printf '%s' "$SHARED_JSON" | jq "['id']")"
echo "  Shared team: $SHARED_ID ($TEAM_SHARED)"

as_admin teams add-member "$SHARED_ID" "$USER_A" >/dev/null 2>&1 \
  && pass "$USER_A added to the shared team" \
  || fail "could not add $USER_A to the shared team"
as_admin teams add-member "$SHARED_ID" "$USER_B" >/dev/null 2>&1 \
  && pass "$USER_B added to the shared team" \
  || fail "could not add $USER_B to the shared team"

SCHED_SHARED="$(psqlq "INSERT INTO schedules (id, name, cron, prompt, provider, scope_preset, team_id, enabled)
  VALUES (gen_random_uuid(), 'cli-shared-$USER_A', '30 4 * * *', 'cli users test', '', '', '$SHARED_ID', true)
  RETURNING id")"
[ -n "$SCHED_SHARED" ] || { echo "FATAL: could not insert the shared-team schedule"; exit 1; }
echo "  Shared-team schedule: $SCHED_SHARED"

# The throwaway user sees both teams and the shared schedule through the CLI.
# The CLI's teams list has no count field, so the teams are counted here.
A_TEAMS_COUNT_JSON="$(run_as "$USER_A" "$A_PASS" teams list --output json 2>/dev/null)" || true
A_TEAM_COUNT="$(printf '%s' "$A_TEAMS_COUNT_JSON" | python3 -c "
import json,sys
try:
    print(len(json.load(sys.stdin)['teams']))
except Exception as e:
    print('error: %s' % e)")"
if [ "$A_TEAM_COUNT" = "2" ]; then
  pass "$USER_A sees 2 teams (personal + shared)"
else
  fail "$USER_A sees $A_TEAM_COUNT teams (expected 2)"
fi
A_SCHEDS="$(run_as "$USER_A" "$A_PASS" schedules list --team "$SHARED_ID" --output json 2>"$SECDIR/a-scheds.err")" || true
if printf '%s' "$A_SCHEDS" | grep -q "$SCHED_SHARED"; then
  pass "$USER_A sees the shared team's schedule via the CLI"
else
  fail "$USER_A cannot see the shared team's schedule: $(cat "$SECDIR/a-scheds.err")"
fi

# --- Setup: sessions on the personal team ---
log "Setup: sessions on the personal team"

# Like test-users-admin.sh: the session rows are inserted straight into the
# database so one is held at "running" (a dispatched session races the
# container runtime and can finish first). One completed session with a
# transcript proves the history stays readable after the delete.
SESS_DONE="$(psqlq "INSERT INTO sessions (id, task_id, submitter, prompt, provider, started_at, finished_at, exit_code, team_id, outcome, transcript)
  VALUES (gen_random_uuid(), gen_random_uuid(), '$USER_A', 'cli users test (done)', 'default', NOW(), NOW(), 0, '$PTA_ID', 'completed', '[{\"type\":\"message\",\"content\":\"hello from the cli test\"}]')
  RETURNING id")"
SESS_RUN="$(psqlq "INSERT INTO sessions (id, task_id, submitter, prompt, provider, started_at, team_id, outcome, transcript)
  VALUES (gen_random_uuid(), gen_random_uuid(), '$USER_A', 'cli users test (running)', 'default', NOW(), '$PTA_ID', 'running', '[{\"type\":\"message\",\"content\":\"still going\"}]')
  RETURNING id")"
[ -n "$SESS_DONE" ] && [ -n "$SESS_RUN" ] || { echo "FATAL: could not insert sessions"; exit 1; }
echo "  Completed session: $SESS_DONE"
echo "  Running session:   $SESS_RUN"

# --- Test: users inspect shows the whole ownership picture ---
log "Test: users inspect shows sessions, schedules and teams"

INSPECT_JSON="$(as_admin users inspect "$USER_A" --output json 2>/dev/null)" \
  || fail "users inspect failed on $USER_A"
if printf '%s' "$INSPECT_JSON" | grep -q "$SESS_RUN"; then
  pass "users inspect lists the sessions"
else
  fail "users inspect does not list the sessions"
fi
if printf '%s' "$INSPECT_JSON" | grep -q "$SCHED_PERSONAL"; then
  pass "users inspect lists the personal-team schedule"
else
  fail "users inspect does not list the personal-team schedule"
fi
if printf '%s' "$INSPECT_JSON" | grep -q "$SCHED_SHARED"; then
  pass "users inspect lists the shared-team schedule"
else
  fail "users inspect does not list the shared-team schedule"
fi

# --- Test: password reset ---
log "Test: users reset-password"

if as_admin users reset-password "$USER_A" --password-out "$A_PASS2_FILE" 2>"$SECDIR/a-reset.err"; then
  pass "Password reset for $USER_A"
else
  fail "Password reset failed: $(cat "$SECDIR/a-reset.err")"
fi
FILEMODE="$(stat -c '%a' "$A_PASS2_FILE")"
if [ "$FILEMODE" = "600" ]; then
  pass "New password file has mode 0600"
else
  fail "New password file has mode $FILEMODE (expected 600)"
fi
A_PASS2="$(cat "$A_PASS2_FILE")"

if run_as "$USER_A" "$A_PASS" teams list >/dev/null 2>&1; then
  fail "The old password still works"
else
  pass "The old password no longer works"
fi
if run_as "$USER_A" "$A_PASS2" teams list >/dev/null 2>&1; then
  pass "The new password works"
else
  fail "The new password does not work"
fi
A_PASS="$A_PASS2"

# --- Test: set-admin true and back ---
log "Test: users set-admin"

if as_admin users set-admin "$USER_A" true 2>/dev/null; then
  pass "$USER_A made an admin"
else
  fail "set-admin true failed"
fi
if run_as "$USER_A" "$A_PASS" users list --output json >/dev/null 2>&1; then
  pass "$USER_A can run admin CLI commands while an admin"
else
  fail "$USER_A cannot run admin CLI commands while an admin"
fi
if as_admin users set-admin "$USER_A" false 2>/dev/null; then
  pass "$USER_A demoted back to a regular user"
else
  fail "set-admin false failed"
fi
if run_as "$USER_A" "$A_PASS" users list >/dev/null 2>&1; then
  fail "$USER_A can still run admin CLI commands after demotion"
else
  pass "$USER_A can no longer run admin CLI commands"
fi

# --- Test: delete refuses your own account (client-side) ---
log "Test: delete refuses your own account"

OUT="$(as_admin users delete admin --confirm 2>&1)" && fail "Self-delete exited 0" || true
if echo "$OUT" | grep -q "own account"; then
  pass "Self-delete refused with the own-account message"
else
  fail "Self-delete message does not mention the own account: $OUT"
fi

# --- Test: delete without --confirm only shows what the user owns ---
log "Test: delete without --confirm does not delete"

OUT="$(as_admin users delete "$USER_A" 2>&1)"
if echo "$OUT" | grep -q "Not deleted"; then
  pass "delete without --confirm leaves the user in place"
else
  fail "delete without --confirm did not report 'Not deleted': $OUT"
fi
if listed "$USER_A"; then
  pass "$USER_A still listed after the dry-run delete"
else
  fail "$USER_A disappeared after a dry-run delete"
fi

# --- Test: delete refused while a session is running, and names it ---
log "Test: delete refused while a session is running"

OUT="$(as_admin users delete "$USER_A" --confirm 2>&1)" && fail "delete exited 0 while a session runs" || true
if echo "$OUT" | grep -q "$SESS_RUN"; then
  pass "Refusal names the running session"
else
  fail "Refusal does not name the running session: $OUT"
fi
if listed "$USER_A"; then
  pass "$USER_A still listed after the refused delete"
else
  fail "$USER_A disappeared despite the refused delete"
fi

# --- Test: the last-admin guard ---
log "Test: the last-admin guard"

# Approach: $USER_B is promoted, then demotes 'admin', leaving $USER_B as
# the only admin. From that state the guard is provable without ever
# endangering the real admin account: demoting the last admin and deleting
# your own (sole-admin) account are both refused.
as_admin users set-admin "$USER_B" true >/dev/null 2>&1 \
  || fail "could not make $USER_B an admin"
if run_as "$USER_B" "$B_PASS" users set-admin admin false >/dev/null 2>&1; then
  pass "$USER_B demoted the other admin"
else
  fail "$USER_B could not demote the other admin"
fi
B_USERS="$(run_as "$USER_B" "$B_PASS" users list --output json 2>/dev/null)"
ADMIN_COUNT="$(printf '%s' "$B_USERS" | python3 -c "
import json,sys
print(sum(1 for u in json.load(sys.stdin)['users'] if u['is_admin']))")"
if [ "$ADMIN_COUNT" = "1" ]; then
  pass "Only one admin remains"
else
  fail "Admin count is $ADMIN_COUNT (expected 1)"
fi
OUT="$(run_as "$USER_B" "$B_PASS" users set-admin "$USER_B" false 2>&1)" \
  && fail "demoting the last admin exited 0" || true
# The server refuses changing your own admin status before the last-admin
# check is reached, so through the CLI this is the refusal the sole admin
# gets. The last-admin 409 itself is covered by the Go test.
if echo "$OUT" | grep -q "cannot change your own admin status"; then
  pass "The sole admin cannot demote themselves"
else
  fail "Sole-admin self-demotion message is wrong: $OUT"
fi
OUT="$(run_as "$USER_B" "$B_PASS" users delete "$USER_B" --confirm 2>&1)" \
  && fail "sole-admin self-delete exited 0" || true
if echo "$OUT" | grep -q "own account"; then
  pass "The sole admin cannot delete their own account"
else
  fail "Sole-admin self-delete message is wrong: $OUT"
fi
# Restore: $USER_B re-promotes 'admin' and steps down.
run_as "$USER_B" "$B_PASS" users set-admin admin true >/dev/null 2>&1 \
  || fail "could not restore the admin account"
as_admin users set-admin "$USER_B" false >/dev/null 2>&1 \
  || fail "could not demote $USER_B again"

# --- Test: the shared team before the delete ---
log "Test: shared team state before the delete"

# Compare only the stable fields: the scheduler may touch next_run at any
# time, so the raw listing is not byte-stable.
shared_fingerprint() {
  python3 -c "
import json,sys
d=json.load(sys.stdin)
scheds=sorted((s['id'], s['name'], s['cron'], s['enabled']) for s in d.get('schedules',[]))
print(scheds)"
}
SHARED_BEFORE="$(as_admin schedules list --team "$SHARED_ID" --output json 2>"$SECDIR/shared-before.err")" || true
SHARED_BEFORE_FP="$(printf '%s' "$SHARED_BEFORE" | shared_fingerprint)"
if printf '%s' "$SHARED_BEFORE" | grep -q "$SCHED_SHARED"; then
  pass "Admin sees the shared team's schedule before the delete"
else
  fail "Shared schedule not visible before the delete: $(cat "$SECDIR/shared-before.err")"
fi

# End the running session so the delete can go through.
psqlq "UPDATE sessions SET outcome='completed', finished_at=NOW(), exit_code=0 WHERE id='$SESS_RUN'" > /dev/null

# --- Test: the delete itself ---
log "Test: users delete"

if as_admin users delete "$USER_A" --confirm >"$SECDIR/a-delete.out" 2>&1; then
  pass "$USER_A deleted"
else
  fail "delete failed: $(cat "$SECDIR/a-delete.out")"
fi

if listed "$USER_A"; then
  fail "$USER_A still listed after the delete"
else
  pass "$USER_A no longer listed"
fi
if as_admin users inspect "$USER_A" >/dev/null 2>&1; then
  fail "users inspect still works on the deleted user"
else
  pass "users inspect refuses the deleted user"
fi

# --- Test: session history stays and an admin can still read it ---
log "Test: an admin reads the deleted user's sessions"

ADMIN_TEAMS="$(as_admin teams list --output json 2>/dev/null)"
ADMIN_TEAM_ID="$(printf '%s' "$ADMIN_TEAMS" | python3 -c "
import json,sys
teams=json.load(sys.stdin)['teams']
print(next((t['id'] for t in teams if t['is_personal']), ''))")"
[ -n "$ADMIN_TEAM_ID" ] || { echo "FATAL: admin has no personal team to scope the reads"; exit 1; }

if as_admin status "$SESS_DONE" --team "$ADMIN_TEAM_ID" >/dev/null 2>&1; then
  pass "alcove status reads the deleted user's completed session"
else
  fail "alcove status cannot read the deleted user's completed session"
fi
if as_admin status "$SESS_RUN" --team "$ADMIN_TEAM_ID" >/dev/null 2>&1; then
  pass "alcove status reads the formerly running session"
else
  fail "alcove status cannot read the formerly running session"
fi
TRANSCRIPT="$(as_admin logs "$SESS_DONE" --team "$ADMIN_TEAM_ID" 2>/dev/null)" || true
if echo "$TRANSCRIPT" | grep -q "hello from the cli test"; then
  pass "alcove logs reads the deleted user's transcript"
else
  fail "alcove logs cannot read the transcript of $SESS_DONE"
fi

# --- Test: the personal team is gone, the shared team is intact ---
log "Test: personal team gone, shared team intact"

PERSONAL_LEFT="$(psqlq "SELECT COUNT(*) FROM teams WHERE id='$PTA_ID'")"
if [ "$PERSONAL_LEFT" = "0" ]; then
  pass "The personal team is gone"
else
  fail "The personal team still exists"
fi
PERSONAL_SCHED_LEFT="$(psqlq "SELECT COUNT(*) FROM schedules WHERE id='$SCHED_PERSONAL'")"
if [ "$PERSONAL_SCHED_LEFT" = "0" ]; then
  pass "The personal team's schedule is gone"
else
  fail "The personal team's schedule still exists"
fi
PERSONAL_CRED_LEFT="$(psqlq "SELECT COUNT(*) FROM provider_credentials WHERE team_id='$PTA_ID'")"
if [ "$PERSONAL_CRED_LEFT" = "0" ]; then
  pass "The personal team's credential is gone"
else
  fail "$PERSONAL_CRED_LEFT credentials of the personal team still exist"
fi
SESSIONS_LEFT="$(psqlq "SELECT COUNT(*) FROM sessions WHERE id IN ('$SESS_DONE','$SESS_RUN') AND team_id IS NULL")"
if [ "$SESSIONS_LEFT" = "2" ]; then
  pass "Both sessions stayed and detached from the deleted team"
else
  fail "Expected 2 detached sessions, found $SESSIONS_LEFT"
fi

SHARED_AFTER="$(as_admin schedules list --team "$SHARED_ID" --output json 2>"$SECDIR/shared-after.err")" || true
SHARED_AFTER_FP="$(printf '%s' "$SHARED_AFTER" | shared_fingerprint)"
if [ "$SHARED_BEFORE_FP" = "$SHARED_AFTER_FP" ]; then
  pass "The shared team's schedule is identical before and after the delete"
else
  fail "The shared team's schedule changed across the delete"
fi
if printf '%s' "$SHARED_AFTER" | grep -q "$SCHED_SHARED"; then
  pass "The shared team's schedule is still there"
else
  fail "The shared team's schedule disappeared: $(cat "$SECDIR/shared-after.err")"
fi

# The other member still sees the shared team and its schedule.
B_TEAMS_AFTER="$(run_as "$USER_B" "$B_PASS" teams list --output json 2>/dev/null)" || true
if printf '%s' "$B_TEAMS_AFTER" | grep -q "\"$SHARED_ID\""; then
  pass "$USER_B still sees the shared team"
else
  fail "$USER_B no longer sees the shared team"
fi
B_SCHEDS_AFTER="$(run_as "$USER_B" "$B_PASS" schedules list --team "$SHARED_ID" --output json 2>"$SECDIR/b-scheds-after.err")" || true
if printf '%s' "$B_SCHEDS_AFTER" | grep -q "$SCHED_SHARED"; then
  pass "$USER_B still sees the shared team's schedule"
else
  fail "$USER_B cannot see the shared team's schedule anymore: $(cat "$SECDIR/b-scheds-after.err")"
fi

# --- Cleanup: remove what is left, best effort ---
log "Cleanup"

# Best effort only: anything left behind carries a per-run unique name, so
# a rerun never collides.
as_admin users delete "$USER_B" --confirm >/dev/null 2>&1 || true
as_admin teams delete "$SHARED_ID" >/dev/null 2>&1 || true

echo ""
echo "Results: $PASS passed, $FAIL failed"
[ "$FAIL" -eq 0 ]
