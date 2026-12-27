#!/bin/bash
# test-users-admin.sh — Admin user management: safe deletion.
#
# Verifies that:
#   - Deleting a user is refused while their personal team has a running
#     session, and the refusal names the session.
#   - After deletion, an admin can still open the deleted user's session
#     and its transcript (the session's team is gone; team_id is NULL).
#   - The user is gone from the user list afterwards.
#
# Prerequisites:
#   - Bridge running at BRIDGE_URL (default http://localhost:8080)
#   - AUTH_BACKEND=postgres, ADMIN_PASSWORD set in the environment
#
# Usage:
#   ADMIN_PASSWORD=<pw> ./scripts/test-users-admin.sh

set -euo pipefail

BRIDGE_URL="${BRIDGE_URL:-http://localhost:8080}"
PASS=0
FAIL=0

log() { echo ">>> $*"; }
pass() { echo "  PASS: $*"; PASS=$((PASS+1)); }
fail() { echo "  FAIL: $*"; FAIL=$((FAIL+1)); }

jsonget() { python3 -c "import json,sys; print(json.load(sys.stdin).get('$1',''))"; }

log "Setting up..."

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

curl -s -X POST "$BRIDGE_URL/api/v1/users" \
  -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H "Content-Type: application/json" \
  -d "{\"username\":\"$DELUSER\",\"password\":\"$DELPASS\",\"is_admin\":false}" > /dev/null

USER_TOKEN=$(curl -s -X POST "$BRIDGE_URL/api/v1/auth/login" \
  -H "Content-Type: application/json" \
  -d "{\"username\":\"$DELUSER\",\"password\":\"$DELPASS\"}" | jsonget token)
if [ -z "$USER_TOKEN" ]; then
  echo "FATAL: created user cannot log in"
  exit 1
fi

# The user starts a session. It lands on their personal team. Even if the
# dispatch itself fails right away, the session row exists with a team_id;
# if it already finished, the running-refusal test below is skipped and
# the rest still runs.
SESSION_ID=$(curl -s -X POST "$BRIDGE_URL/api/v1/sessions" \
  -H "Authorization: Bearer $USER_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"prompt":"user admin delete test","provider":"default","timeout":60}' | jsonget id)
echo "  Session: $SESSION_ID"

if [ -z "$SESSION_ID" ]; then
  echo "  SKIP: no session could be created (no provider configured); session tests need one"
  exit 0
fi

# --- Test: delete refused while the session is running ---
log "Test: delete refused while a session is running"

STATUS=$(curl -s "$BRIDGE_URL/api/v1/sessions/$SESSION_ID" \
  -H "Authorization: Bearer $USER_TOKEN" | jsonget status)
echo "  Session status: $STATUS"

if [ "$STATUS" = "running" ] || [ "$STATUS" = "pending" ] || [ -z "$STATUS" ]; then
  HTTP_CODE=$(curl -s -o /dev/null -w "%{http_code}" -X DELETE \
    "$BRIDGE_URL/api/v1/users/$DELUSER" \
    -H "Authorization: Bearer $ADMIN_TOKEN")
  if [ "$HTTP_CODE" = "409" ]; then
    pass "Delete while running returns 409"
  else
    fail "Delete while running returns $HTTP_CODE (expected 409)"
  fi

  BODY=$(curl -s -X DELETE "$BRIDGE_URL/api/v1/users/$DELUSER" \
    -H "Authorization: Bearer $ADMIN_TOKEN")
  if echo "$BODY" | grep -q "$SESSION_ID"; then
    pass "Refusal names the running session"
  else
    fail "Refusal does not name the running session: $BODY"
  fi
else
  echo "  SKIP: session already finished before the running-refusal check"
fi

# --- Test: after deletion, admin can open the session and transcript ---
log "Test: admin opens a deleted user's session and transcript"

# Force completion so nothing is running anymore, then delete the user.
curl -s -X POST "$BRIDGE_URL/api/v1/sessions/$SESSION_ID/status" \
  -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"status":"completed","exit_code":0}' > /dev/null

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
