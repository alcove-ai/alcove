#!/usr/bin/env bash
# Tests for staging-tests/run.sh against a fake Bridge (fake_bridge.py), run
# in CI. Covers the deciding checks (health + exact version) and every work
# check (sign-in, leftovers, dispatch, completion with the pod-hostname
# proof, delete, cleanup), in both modes: report (work checks decide nothing)
# and decide (a failed work check fails the suite). Credential masking is
# asserted by making the fake leak the password back and checking the
# suite's own output never contains it.

set -uo pipefail

here="$(cd "$(dirname "$0")" && pwd)"

failures=0
ok() { echo "ok   $1"; }
bad() { echo "FAIL $1"; failures=$(( failures + 1 )); }

# Every fake Bridge this script starts is killed on exit, success or
# failure, so a leftover process can never hold the output pipe open.
declare -a fake_pids=()
kill_fakes() {
  local p
  for p in "${fake_pids[@]}"; do kill "$p" 2>/dev/null; done
}
trap kill_fakes EXIT

# assert_in NAME NEEDLE [FILE]
assert_in() {
  if grep -qF -- "$2" "${3:-$out}"; then ok "$1"; else bad "$1: missing: $2"; fi
}
assert_not_in() {
  if grep -qF -- "$2" "${3:-$out}"; then bad "$1: present: $2"; else ok "$1"; fi
}

# run_case NAME EXPECTED_EXIT [extra env assignments...]
# Starts a fresh fake Bridge, runs run.sh against it with shrunken step
# timeouts, captures the output in $out and the fake's event log in $events.
run_case() {
  local name="$1" want="$2"
  shift 2
  work="$(mktemp -d)"
  out="$work/out"
  events="$work/events"
  : > "$events"
  port_file="$work/port"
  env FAKE_STATE_FILE="$events" FAKE_PORT=0 "$@" \
    python3 "$here/fake_bridge.py" > "$port_file" &
  fake_pid=$!
  fake_pids+=("$fake_pid")
  for _ in $(seq 1 50); do
    [ -s "$port_file" ] && break
    sleep 0.1
  done
  port="$(cat "$port_file")"

  env ALCOVE_TARGET_URL="http://127.0.0.1:$port" \
      ALCOVE_EXPECTED_VERSION="9.9.9" \
      ALCOVE_STAGING_TEST_USERNAME="suite" \
      ALCOVE_STAGING_TEST_PASSWORD="s3cret-p4ssw0rd" \
      ALCOVE_SUITE_LOGIN_TIMEOUT=5 \
      ALCOVE_SUITE_REQUEST_TIMEOUT=5 \
      ALCOVE_SUITE_TASK_TIMEOUT=2 \
      ALCOVE_SUITE_WAIT_TIMEOUT=3 \
      ALCOVE_SUITE_POLL_INTERVAL=0.2 \
      "$@" \
      bash "$here/run.sh" > "$out" 2>&1
  got=$?
  if [ "$got" != "$want" ]; then
    bad "$name: run.sh exited $got, want $want"
    sed 's/^/    /' "$out"
  else
    ok "$name (exit $got)"
  fi
}

LEFTOVER_RUNNING='{"id":"11111111-1111-1111-1111-111111111111","task_id":"11111111-1111-1111-1111-111111111112","submitter":"suite","prompt":"ALCOVE-SUITE-MARKER-oldrun0000000000","status":"running","started_at":"2026-12-25T00:00:00Z"}'
LEFTOVER_DONE='{"id":"22222222-2222-2222-2222-222222222222","task_id":"22222222-2222-2222-2222-222222222223","submitter":"suite","prompt":"ALCOVE-SUITE-MARKER-anotheroldrun00000","status":"completed","exit_code":0,"started_at":"2026-12-25T00:00:00Z"}'
# Foreign sessions the cleanup must leave alone: another user's session with
# the suite's marker in its prompt, and the test user's own real session
# whose prompt has no marker.
FOREIGN_USER='{"id":"33333333-3333-3333-3333-333333333333","task_id":"33333333-3333-3333-3333-333333333334","submitter":"someone-else","prompt":"ALCOVE-SUITE-MARKER-looksalike000000","status":"running","started_at":"2026-12-25T00:00:00Z"}'
FOREIGN_PROMPT='{"id":"44444444-4444-4444-4444-444444444444","task_id":"44444444-4444-4444-4444-444444444445","submitter":"suite","prompt":"a real session of the test user","status":"running","started_at":"2026-12-25T00:00:00Z"}'

# --- the pass route, decide mode, with both kinds of leftover -----------

run_case "decide mode: full pass, leftovers cleaned" 0 \
  FAKE_LEFTOVERS="[$LEFTOVER_RUNNING,$LEFTOVER_DONE,$FOREIGN_USER,$FOREIGN_PROMPT]" \
  ALCOVE_SUITE_MODE=decide
assert_in  "pass: sign-in reported" "REPORT: PASS sign-in"
assert_in  "pass: leftovers cleaned" "REPORT: PASS leftovers"
assert_in  "pass: dispatch reported" "REPORT: PASS dispatch"
assert_in  "pass: pod hostname proof" "ran as pod drill-alcove-task-"
assert_in  "pass: delete reported" "REPORT: PASS delete"
assert_in  "pass: cleanup reported" "REPORT: PASS cleanup"
assert_in  "pass: summary line" "REPORT: staging-work checks: 6 passed, 0 failed, 0 skipped"
assert_in  "pass: leftover cancelled then deleted (cancel)" '"event": "cancel", "id": "11111111-1111-1111-1111-111111111111"' "$events"
assert_in  "pass: leftover deleted" '"event": "delete", "id": "11111111-1111-1111-1111-111111111111"' "$events"
assert_in  "pass: completed leftover deleted" '"event": "delete", "id": "22222222-2222-2222-2222-222222222222"' "$events"
assert_not_in "pass: foreign user session untouched" '"id": "33333333-3333-3333-3333-333333333333"' "$events"
assert_not_in "pass: foreign prompt session untouched" '"id": "44444444-4444-4444-4444-444444444444"' "$events"
own_delete_count="$(grep -c '"event": "delete"' "$events")"
if [ "$own_delete_count" -eq 3 ]; then
  ok "pass: own session deleted too, and only the suite's own"
else
  bad "pass: own session deleted too: $own_delete_count deletes (want exactly 3) in $events"
fi
kill "$fake_pid" 2>/dev/null

# --- the deciding checks still decide in report mode ---------------------

run_case "report mode: health failure still fails" 1 \
  FAKE_HEALTH='{"status":"unhealthy","runtime":"kubernetes","db":true,"version":"9.9.9"}' \
  ALCOVE_SUITE_MODE=report
assert_in "unhealthy: fail line" "FAIL: install not healthy"
kill "$fake_pid" 2>/dev/null

run_case "report mode: wrong version still fails" 1 \
  ALCOVE_SUITE_MODE=report ALCOVE_EXPECTED_VERSION=9.9.8
assert_in "wrong version: fail line" "FAIL: wrong version"
kill "$fake_pid" 2>/dev/null

# --- work-check failures: decide fails, report reports -------------------

run_case "decide mode: login failure fails the suite" 1 \
  FAKE_LOGIN_FAIL=401 ALCOVE_SUITE_MODE=decide
assert_in "login fail: reported" "REPORT: FAIL sign-in"
kill "$fake_pid" 2>/dev/null

run_case "report mode: login failure decides nothing" 0 \
  FAKE_LOGIN_FAIL=401 ALCOVE_SUITE_MODE=report
assert_in "login fail (report): reported" "REPORT: FAIL sign-in"
assert_in "login fail (report): summary" "REPORT: staging-work checks: 5 passed, 1 failed, 0 skipped"
kill "$fake_pid" 2>/dev/null

run_case "default mode is report: login failure exits 0" 0 \
  FAKE_LOGIN_FAIL=401
kill "$fake_pid" 2>/dev/null

# --- masking ---------------------------------------------------------------

run_case "masking: leaked password never in output (decide)" 1 \
  FAKE_LOGIN_FAIL=500 ALCOVE_SUITE_MODE=decide
assert_in  "masking: redaction marker present" "**REDACTED**"
assert_not_in "masking: raw password absent" "s3cret-p4ssw0rd"
kill "$fake_pid" 2>/dev/null

# --- the task itself -------------------------------------------------------

run_case "decide mode: wrong marker fails" 1 \
  FAKE_SESSION_MODE=wrong-marker ALCOVE_SUITE_MODE=decide
assert_in "wrong marker: reported" "REPORT: FAIL completion"
kill "$fake_pid" 2>/dev/null

run_case "decide mode: task ends as error" 1 \
  FAKE_SESSION_MODE=error ALCOVE_SUITE_MODE=decide
assert_in "error task: reported" "task ended as error"
kill "$fake_pid" 2>/dev/null

run_case "decide mode: hung task hits the suite's own deadline" 1 \
  FAKE_SESSION_MODE=never ALCOVE_SUITE_MODE=decide
assert_in "hung task: timeout reported" "timeout after 3s"
# The hung task was cancelled and deleted by the always-run cleanup.
assert_in "hung task: cancelled by cleanup" '"event": "cancel"' "$events"
assert_in "hung task: deleted by cleanup" '"event": "delete"' "$events"
kill "$fake_pid" 2>/dev/null

run_case "decide mode: hostname proof enforced" 1 \
  FAKE_SESSION_MODE=wrong-host ALCOVE_SUITE_MODE=decide
assert_in "wrong host: reported" "no pod hostname proof"
kill "$fake_pid" 2>/dev/null

# --- cleanup, leftovers, and the no-login window ---------------------------

run_case "decide mode: delete failure fails the suite" 1 \
  FAKE_DELETE_FAIL=500 ALCOVE_SUITE_MODE=decide
assert_in "delete fail: step reported" "REPORT: FAIL delete"
assert_in "delete fail: cleanup reported" "REPORT: FAIL cleanup"
kill "$fake_pid" 2>/dev/null

run_case "decide mode: failing run still cleans leftovers" 1 \
  FAKE_LEFTOVERS="[$LEFTOVER_RUNNING,$FOREIGN_USER]" \
  FAKE_SESSION_MODE=error ALCOVE_SUITE_MODE=decide
assert_in "leftovers on failure: cancelled" '"event": "cancel", "id": "11111111-1111-1111-1111-111111111111"' "$events"
assert_in "leftovers on failure: deleted" '"event": "delete", "id": "11111111-1111-1111-1111-111111111111"' "$events"
assert_not_in "leftovers on failure: foreign untouched" '"id": "33333333-3333-3333-3333-333333333333"' "$events"
kill "$fake_pid" 2>/dev/null

# --- masking of the escaped password ---------------------------------------

# A password with a quote and a backslash reaches the Bridge JSON-escaped;
# the fake leaks both forms back, and neither may appear in the output.
run_case "masking: escaped password never in output" 1 \
  FAKE_CREDENTIALS='suite:p"ss\w0rd' \
  FAKE_LOGIN_FAIL=500 ALCOVE_SUITE_MODE=decide
assert_in     "masking (escaped): redaction marker present" "**REDACTED**"
assert_not_in "masking (escaped): raw password absent" 'p"ss\w0rd'
assert_not_in "masking (escaped): escaped password absent" 'p\"ss\\w0rd'
kill "$fake_pid" 2>/dev/null

# Go's JSON encoder (the Bridge's writeJSON) escapes <, >, & and control
# characters as \u00XX even when the password itself contains none, and a
# server echoing the raw request body re-encodes the escapes a second time.
# The fake leaks both forms; neither may appear in the output.
run_case "masking: Go-escaped HTML and newline never in output" 1 \
  FAKE_CREDENTIALS=$'suite:p<s\ns&w>x' \
  FAKE_LOGIN_FAIL=500 ALCOVE_SUITE_MODE=decide
assert_in     "masking (go): redaction marker present" "**REDACTED**"
assert_not_in "masking (go): Go-escaped form absent" 'p\u003cs\ns\u0026w\u003ex'
assert_not_in "masking (go): double-escaped form absent" 'p\\u003cs\\ns\\u0026w\\u003ex'
assert_not_in "masking (go): raw head absent" 'p<s'
assert_not_in "masking (go): raw tail absent" 'w>x'
kill "$fake_pid" 2>/dev/null

run_case "report mode: no login skips work checks" 0 \
  FAKE_LOGIN_FAIL=401 ALCOVE_SUITE_MODE=report \
  ALCOVE_STAGING_TEST_USERNAME= ALCOVE_STAGING_TEST_PASSWORD=
assert_in "no login: skip line" "REPORT: SKIP work-checks"
assert_in "no login: skip counted" "0 passed, 0 failed, 1 skipped"
kill "$fake_pid" 2>/dev/null

run_case "decide mode: no login fails the suite" 1 \
  FAKE_LOGIN_FAIL=401 ALCOVE_SUITE_MODE=decide \
  ALCOVE_STAGING_TEST_USERNAME= ALCOVE_STAGING_TEST_PASSWORD=
assert_in "no login (decide): fail line" "FAIL: decide mode requires the test login"
kill "$fake_pid" 2>/dev/null

# --- a final sanity check on the unreachable case --------------------------

work="$(mktemp -d)"
out="$work/out"
ALCOVE_TARGET_URL="http://127.0.0.1:1" ALCOVE_EXPECTED_VERSION="9.9.9" \
  ALCOVE_SUITE_LOGIN_TIMEOUT=2 \
  bash "$here/run.sh" > "$out" 2>&1 \
  && bad "unreachable: run.sh exited 0, want 1" \
  || ok "unreachable: run.sh fails"

if [ "$failures" != 0 ]; then
  echo "$failures staging test(s) failed"
  exit 1
fi
echo "staging suite tests: all green"
