#!/bin/bash
# test-users-admin.sh — Admin user management: safe deletion.
#
# Verifies that:
#   - Deleting a user is refused while their personal team has a running
#     session or workflow run, and the refusal names it.
#   - After deletion, an admin can still open the deleted user's session,
#     transcript and workflow run (the team is gone; team_id is NULL).
#   - The user is gone from the user list afterwards.
#
# The running session and workflow run are inserted straight into the
# database so they hold at "running" for the refusal checks: a dispatched
# session races the container runtime and can finish first, which used to
# skip the refusal test silently. Every setup step is fatal: this suite
# must never pass by testing nothing.
#
# Prerequisites:
#   - Bridge running at BRIDGE_URL (default http://localhost:8080)
#   - AUTH_BACKEND=postgres, ADMIN_PASSWORD set in the environment
#   - The Ledger database reachable at DB_DSN
#     (default postgres://alcove:alcove@localhost:5432/alcove?sslmode=disable)
#
# Usage:
#   ADMIN_PASSWORD=<pw> ./scripts/test-users-admin.sh

set -euo pipefail

BRIDGE_URL="${BRIDGE_URL:-http://localhost:8080}"
DB_DSN="${DB_DSN:-postgres://alcove:alcove@localhost:5432/alcove?sslmode=disable}"
PASS=0
FAIL=0

log() { echo ">>> $*"; }
pass() { echo "  PASS: $*"; PASS=$((PASS+1)); }
fail() { echo "  FAIL: $*"; FAIL=$((FAIL+1)); }

jsonget() { python3 -c "import json,sys; print(json.load(sys.stdin).get('$1',''))"; }

psqlq() { psql "$DB_DSN" -tAqc "$1"; }

log "Setting up..."

command -v psql > /dev/null || { echo "FATAL: psql is not available"; exit 1; }

ADMIN_TOKEN=$(curl -s -X POST "$BRIDGE_URL/api/v1/auth/login" \
  -H "Content-Type: application/json" \
  -d "{\"username\":\"admin\",\"password\":\"${ADMIN_PASSWORD}\"}" | jsonget token)
if [ -z "$ADMIN_TOKEN" ]; then
  echo "FATAL: admin login failed"
  exit 1
fi

# A unique username so reruns do not collide.
DELUSER="del-user-$$"
DELPASS="deluser123"

CREATE_CODE=$(curl -s -o /dev/null -w "%{http_code}" -X POST "$BRIDGE_URL/api/v1/users" \
  -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H "Content-Type: application/json" \
  -d "{\"username\":\"$DELUSER\",\"password\":\"$DELPASS\",\"is_admin\":false}")
if [ "$CREATE_CODE" != "201" ] && [ "$CREATE_CODE" != "200" ]; then
  echo "FATAL: user creation returned $CREATE_CODE (expected 201 or 200)"
  exit 1
fi

USER_TOKEN=$(curl -s -X POST "$BRIDGE_URL/api/v1/auth/login" \
  -H "Content-Type: application/json" \
  -d "{\"username\":\"$DELUSER\",\"password\":\"$DELPASS\"}" | jsonget token)
if [ -z "$USER_TOKEN" ]; then
  echo "FATAL: created user cannot log in"
  exit 1
fi

# The personal team is created with the user; the inserted rows hang off it.
PERSONAL_TEAM=$(psqlq "SELECT t.id FROM teams t JOIN team_members tm ON tm.team_id = t.id WHERE tm.username = '$DELUSER' AND t.is_personal LIMIT 1")
if [ -z "$PERSONAL_TEAM" ]; then
  echo "FATAL: personal team for $DELUSER not found in the database"
  exit 1
fi
echo "  Personal team: $PERSONAL_TEAM"

# A session held at "running" by the row itself, not by a dispatched pod.
SESSION_ID=$(psqlq "INSERT INTO sessions (id, task_id, submitter, prompt, provider, started_at, team_id, outcome, transcript)
  VALUES (gen_random_uuid(), gen_random_uuid(), '$DELUSER', 'user admin delete test', 'default', NOW(), '$PERSONAL_TEAM', 'running', '[{\"type\":\"message\",\"content\":\"hello\"}]')
  RETURNING id")
if [ -z "$SESSION_ID" ]; then
  echo "FATAL: could not insert a running session row"
  exit 1
fi
echo "  Session: $SESSION_ID"

# A workflow run held at "running" the same way. Its definition belongs to
# the personal team, so the delete removes it and the run detaches
# (workflow_id goes NULL) but stays readable.
WF_ID="wf-delete-test-$$"
psqlq "INSERT INTO workflows (id, name, definition, owner, team_id)
  VALUES ('$WF_ID', 'delete-test', '{}', '$DELUSER', '$PERSONAL_TEAM')" > /dev/null
RUN_ID="run-$$-$(date +%s)"
psqlq "INSERT INTO workflow_runs (id, workflow_id, status, trigger_type, trigger_ref, step_outputs, team_id, started_at, created_at)
  VALUES ('$RUN_ID', '$WF_ID', 'running', 'manual', 'users-admin-suite', '{}', '$PERSONAL_TEAM', NOW(), NOW())" > /dev/null
echo "  Workflow run: $RUN_ID"

# --- Test: delete refused while the session is running ---
log "Test: delete refused while a session is running"

HTTP_CODE=$(curl -s -o /dev/null -w "%{http_code}" -X DELETE \
  "$BRIDGE_URL/api/v1/users/$DELUSER" \
  -H "Authorization: Bearer $ADMIN_TOKEN")
if [ "$HTTP_CODE" = "409" ]; then
  pass "Delete while a session is running returns 409"
else
  fail "Delete while a session is running returns $HTTP_CODE (expected 409)"
fi

BODY=$(curl -s -X DELETE "$BRIDGE_URL/api/v1/users/$DELUSER" \
  -H "Authorization: Bearer $ADMIN_TOKEN")
if echo "$BODY" | grep -q "$SESSION_ID"; then
  pass "Refusal names the running session"
else
  fail "Refusal does not name the running session: $BODY"
fi

# --- Test: delete refused while the workflow run is running ---
log "Test: delete refused while a workflow run is running"

# The session no longer blocks, so the workflow run is what refuses.
psqlq "UPDATE sessions SET outcome = 'completed', finished_at = NOW(), exit_code = 0 WHERE id = '$SESSION_ID'" > /dev/null

HTTP_CODE=$(curl -s -o /dev/null -w "%{http_code}" -X DELETE \
  "$BRIDGE_URL/api/v1/users/$DELUSER" \
  -H "Authorization: Bearer $ADMIN_TOKEN")
if [ "$HTTP_CODE" = "409" ]; then
  pass "Delete while a workflow run is running returns 409"
else
  fail "Delete while a workflow run is running returns $HTTP_CODE (expected 409)"
fi

BODY=$(curl -s -X DELETE "$BRIDGE_URL/api/v1/users/$DELUSER" \
  -H "Authorization: Bearer $ADMIN_TOKEN")
if echo "$BODY" | grep -q "$RUN_ID"; then
  pass "Refusal names the running workflow run"
else
  fail "Refusal does not name the running workflow run: $BODY"
fi

# --- Test: after deletion, admin can open session, transcript, workflow run ---
log "Test: admin opens a deleted user's session, transcript and workflow run"

psqlq "UPDATE workflow_runs SET status = 'completed', finished_at = NOW() WHERE id = '$RUN_ID'" > /dev/null

DELETE_CODE=$(curl -s -o /dev/null -w "%{http_code}" -X DELETE \
  "$BRIDGE_URL/api/v1/users/$DELUSER" \
  -H "Authorization: Bearer $ADMIN_TOKEN")
if [ "$DELETE_CODE" = "200" ]; then
  pass "User deleted once nothing is running"
else
  BODY=$(curl -s -X DELETE "$BRIDGE_URL/api/v1/users/$DELUSER" \
    -H "Authorization: Bearer $ADMIN_TOKEN")
  fail "User delete returned $DELETE_CODE: $BODY"
  exit 1
fi

HTTP_CODE=$(curl -s -o /dev/null -w "%{http_code}" \
  "$BRIDGE_URL/api/v1/sessions/$SESSION_ID" \
  -H "Authorization: Bearer $ADMIN_TOKEN")
if [ "$HTTP_CODE" = "200" ]; then
  pass "Admin can open the deleted user's session"
else
  fail "Admin gets $HTTP_CODE on the deleted user's session (expected 200)"
fi

HTTP_CODE=$(curl -s -o /dev/null -w "%{http_code}" \
  "$BRIDGE_URL/api/v1/sessions/$SESSION_ID/transcript" \
  -H "Authorization: Bearer $ADMIN_TOKEN")
if [ "$HTTP_CODE" = "200" ]; then
  pass "Admin can open the deleted user's transcript"
else
  fail "Admin gets $HTTP_CODE on the deleted user's transcript (expected 200)"
fi

HTTP_CODE=$(curl -s -o /dev/null -w "%{http_code}" \
  "$BRIDGE_URL/api/v1/workflow-runs/$RUN_ID" \
  -H "Authorization: Bearer $ADMIN_TOKEN")
if [ "$HTTP_CODE" = "200" ]; then
  pass "Admin can open the deleted user's workflow run"
else
  fail "Admin gets $HTTP_CODE on the deleted user's workflow run (expected 200)"
fi

DETACHED=$(psqlq "SELECT COUNT(*) FROM workflow_runs WHERE id = '$RUN_ID' AND team_id IS NULL AND workflow_id IS NULL")
if [ "$DETACHED" = "1" ]; then
  pass "The workflow run stayed and detached from the deleted team and workflow"
else
  fail "The workflow run is gone or still attached (team_id/workflow_id not NULL)"
fi

# --- Test: the user is really gone ---
log "Test: user is gone from the list"

USERS=$(curl -s "$BRIDGE_URL/api/v1/users" \
  -H "Authorization: Bearer $ADMIN_TOKEN")
if echo "$USERS" | grep -q "\"$DELUSER\""; then
  fail "Deleted user still listed"
else
  pass "Deleted user no longer listed"
fi

echo ""
echo "Results: $PASS passed, $FAIL failed"
[ "$FAIL" -eq 0 ]
