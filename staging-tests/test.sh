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
assert_in  "pass: pod hostname proof" "ran as pod alcove-task-"
assert_in  "pass: delete reported" "REPORT: PASS delete"
assert_in  "pass: cleanup reported" "REPORT: PASS cleanup"
assert_in  "pass: summary line" "REPORT: staging-work checks: 6 passed, 0 failed, 13 skipped"
assert_in  "pass: line 6 skipped" "REPORT: SKIP gitlab-publish"
assert_in  "pass: line 7 skipped" "REPORT: SKIP workflow-run"
assert_in  "pass: line 3 skipped" "REPORT: SKIP executable-run"
assert_in  "pass: line 4a skipped" "REPORT: SKIP credential-run"
assert_in  "pass: line 4b skipped" "REPORT: SKIP k8s-cred-run"
assert_in  "pass: line 5 outbound skipped" "REPORT: SKIP outbound"
assert_in  "pass: line 5 model-call skipped" "REPORT: SKIP model-call"
assert_in  "pass: line 8 skipped" "REPORT: SKIP dev-container-run"
assert_in  "pass: line 9 skipped" "REPORT: SKIP timeout-failure"
assert_in  "pass: line 10 skipped" "REPORT: SKIP transcripts"
assert_in  "pass: schedule checks skipped" "REPORT: SKIP schedule-fires"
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
assert_in "login fail (report): summary" "REPORT: staging-work checks: 0 passed, 1 failed, 0 skipped"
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

# --- the schedule checks (fixture repository attached) ----------------------
#
# Shrunk timings: a 4-second slot, 1 second of slack, an 8-second
# stuck-after, and small sync/fire timeouts, so each case runs in seconds.
# The fixture repo URL is never fetched: the fake Bridge plays the syncer.
# The fake fires each slot at a random phase of up to 1 s — like the real
# scheduler's tick landing within the suite's dispatch slack, which it must:
# a slot's count is final once its start plus the slack has passed, so a
# fire has to land inside that window. The deploy time
# (ALCOVE_SUITE_DEPLOYED_AT, required by check 8) is set per case: an
# old deploy when the whole window's history is this version's to answer
# for, a fresh one for the release-crossing and deploy-floor cases.

SCHED_ENV=(
  ALCOVE_SUITE_FIXTURE_REPO_URL="https://example.invalid/fixture-repo"
  ALCOVE_SUITE_FIXTURE_SLOT=4 ALCOVE_SUITE_SCHEDULE_SYNC_TIMEOUT=8
  ALCOVE_SUITE_SCHEDULE_FIRE_TIMEOUT=30 ALCOVE_SUITE_SCHEDULE_SLACK=1
  ALCOVE_SUITE_STUCK_AFTER=8 FAKE_FIXTURE_SLOT=4 FAKE_SCHEDULE_DELAY=1
  FAKE_SCHEDULE_PHASE_MAX=1
  ALCOVE_SUITE_MODE=decide
)

sdir="$(mktemp -d)"
dep_now="$(( $(date -u +%s) ))"
dep_old="$(( $(date -u +%s) - 3600 ))"

# The early cases share SCHED_ENV (which pins the fake's firing phase to
# the suite's slack — the count-final rule requires a fire to land inside
# it); only what differs is spelled out.
run_case "schedule: first run fires and records (decide)" 0 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-a"
assert_in  "schedule: fires reported" "REPORT: PASS schedule-fires"
assert_in  "schedule: fires exactly once" "fired once, on time"
assert_in  "schedule: survival first observation" "REPORT: PASS schedule-survives"
assert_in  "schedule: survival first-observation wording" "first observation: counting from slot"
assert_in  "schedule: full summary" "REPORT: staging-work checks: 13 passed, 0 failed, 6 skipped"
assert_in  "schedule: cred check passed" "REPORT: PASS credential-run"
assert_in  "schedule: cred created" '"event": "cred-create"' "$events"
assert_in  "schedule: cred deleted" '"event": "cred-delete"' "$events"
assert_in  "schedule: k8s check skipped" "REPORT: SKIP k8s-cred-run"
assert_in  "schedule: outbound passed with the fixture repo" "REPORT: PASS outbound"
assert_in  "schedule: model-call skipped without a credential" "REPORT: SKIP model-call"
assert_in  "schedule: dev-container-run skipped without a credential" "REPORT: SKIP dev-container-run"
assert_in  "schedule: repos put" '"event": "repos-put"' "$events"
assert_in  "schedule: fixture entry name" '"alcove-suite-fixture"' "$events"
if grep -q '^checked_until=' "$sdir/state-a" && grep -q '^version=9.9.9$' "$sdir/state-a"; then
  ok "schedule: state file recorded"
else
  bad "schedule: state file recorded: $(cat "$sdir/state-a" 2>/dev/null)"
fi
kill "$fake_pid" 2>/dev/null

# A pre-existing state file 40 seconds back, same version, with the fake
# firing for every slot (60 seconds before attach included): the survival
# check verifies the window's history and prunes what it verified in bulk.
printf 'checked_until=%s\nversion=9.9.9\n' "$(( ($(date -u +%s) - 40) / 4 * 4 ))" > "$sdir/state-b"
run_case "schedule: survival verifies the window's history" 0 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=every \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_old" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-b"
assert_in  "survival: passes" "REPORT: PASS schedule-survives"
assert_in  "survival: slots verified" "slot(s) verified"
assert_in  "survival: bulk pruning reported" "run(s) pruned in bulk"
if grep -q '"event": "bulk-delete"' "$events"; then
  ok "survival: pruned runs bulk-deleted"
else
  bad "survival: pruned runs bulk-deleted: no bulk-delete event in $events"
fi
kill "$fake_pid" 2>/dev/null

printf 'checked_until=%s\nversion=9.9.9\n' "$(( ($(date -u +%s) - 60) / 4 * 4 ))" > "$sdir/state-c"
run_case "schedule: a missed slot fails the release (decide)" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=every \
  FAKE_SCHEDULE_HOLE_AT="$(( ($(date -u +%s) - 8) / 4 * 4 ))" \
  ALCOVE_SUITE_DEPLOYED_AT="$(( $(date -u +%s) - 60 ))" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-c"
assert_in "missed slot: reported" "REPORT: FAIL schedule-survives"
assert_in "missed slot: wording" "no run (missed)"
kill "$fake_pid" 2>/dev/null

printf 'checked_until=%s\nversion=9.9.9\n' "$(( ($(date -u +%s) - 60) / 4 * 4 ))" > "$sdir/state-d"
run_case "schedule: a doubled slot fails the release (decide)" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=every \
  FAKE_DOUBLE_AT="$(( ($(date -u +%s) - 8) / 4 * 4 ))" \
  ALCOVE_SUITE_DEPLOYED_AT="$(( $(date -u +%s) - 60 ))" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-d"
assert_in "doubled slot: reported" "REPORT: FAIL schedule-survives"
assert_in "doubled slot: wording" "want exactly 1 (doubled)"
kill "$fake_pid" 2>/dev/null

printf 'checked_until=%s\nversion=9.9.9\n' "$(( ($(date -u +%s) - 60) / 4 * 4 ))" > "$sdir/state-e"
run_case "schedule: a run stuck across a release fails it (decide)" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=every \
  FAKE_STUCK_AT="$(( ($(date -u +%s) - 8) / 4 * 4 ))" \
  ALCOVE_SUITE_DEPLOYED_AT="$(( $(date -u +%s) - 60 ))" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-e"
assert_in "stuck run: reported" "REPORT: FAIL schedule-survives"
assert_in "stuck run: wording" "still running"
kill "$fake_pid" 2>/dev/null

run_case "schedule: no slot firing fails the release (decide)" 1 \
  "${SCHED_ENV[@]}" \
  ALCOVE_SUITE_SCHEDULE_FIRE_TIMEOUT=6 \
  FAKE_SCHEDULE_MODE=never \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-f"
assert_in "never fires: reported" "REPORT: FAIL schedule-fires"
assert_in "never fires: wording" "no slot fired"
kill "$fake_pid" 2>/dev/null

run_case "schedule: a doubled fresh slot fails the release (decide)" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=double \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-g"
assert_in "fresh doubled: reported" "REPORT: FAIL schedule-fires"
assert_in "fresh doubled: wording" "has 2 runs, want exactly 1"
kill "$fake_pid" 2>/dev/null

run_case "schedule: schedule not appearing fails the release (decide)" 1 \
  "${SCHED_ENV[@]}" \
  ALCOVE_SUITE_SCHEDULE_SYNC_TIMEOUT=3 \
  FAKE_SCHEDULE_MODE=once FAKE_HIDE_SCHEDULE=1 \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-h"
assert_in "no schedule: reported" "REPORT: FAIL schedule-fires"
assert_in "no schedule: wording" "fixture schedule did not appear"
kill "$fake_pid" 2>/dev/null

run_case "schedule: a firing failure decides nothing in report mode" 0 \
  "${SCHED_ENV[@]}" \
  ALCOVE_SUITE_SCHEDULE_FIRE_TIMEOUT=6 \
  FAKE_SCHEDULE_MODE=never ALCOVE_SUITE_MODE=report \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-i"
assert_in "report mode: failure reported only" "REPORT: FAIL schedule-fires"
kill "$fake_pid" 2>/dev/null


# --- the six review fixes, one test each -----------------------------------
#
# Each problem found in the review of the schedule checks gets its own
# test; each one fails against the reviewed head and passes against the
# fixed run.sh. The fake Bridge keeps fired runs "running" for a while
# (FAKE_FIXTURE_RUN_HOLD) and pages the session list at 100 like the real
# one, so the suite's waiting and paging are exercised for real.


# bulk_total [EVENTS] -> how many sessions the suite deleted in bulk.
bulk_total() {
  grep -o '"event": "bulk-delete", "count": [0-9]*' "${1:-$events}" \
    | grep -o '[0-9]*$' | awk '{ s += $1 } END { print s + 0 }'
}

# seeds_for LAST SLOT COUNT -> a JSON list of fixture runs, one per slot,
# ending at the LAST slot boundary. Used to give the install a history
# longer than one page of the session list.
schedule_seeds() {
  python3 -c '
import json, sys, time
last, slot, n = int(sys.argv[1]), int(sys.argv[2]), int(sys.argv[3])
runs = []
for k in range(n):
    st = last - slot * (n - 1 - k)
    runs.append({
        "id": "bbbbbbbb-0000-4000-8000-%012d" % k,
        "task_id": "cccccccc-0000-4000-8000-%012d" % k,
        "started_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(st)),
    })
print(json.dumps(runs))' "$1" "$2" "$3"
}

# 1. Check 7 must wait for the fired run to finish before verifying it:
# the run is still starting when it first appears in the list.
run_case "fix 1: a fired run still starting is waited for" 0 \
  "${SCHED_ENV[@]}" \
  FAKE_FIXTURE_RUN_HOLD=3 FAKE_SCHEDULE_MODE=once \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-fix1"
assert_in "fix 1: fires and verifies" "fired once, on time, completed on a real pod"
assert_in "fix 1: survival first observation" "REPORT: PASS schedule-survives"
kill "$fake_pid" 2>/dev/null

# 2. Check 8 must follow the session list across pages: the fake covers
# 150 slots before attach (more than one page of 100), every slot in the
# window is judged, and the whole history is pruned in bulk. An old deploy
# makes the whole history this version's to answer for.
fix2_first="$(( ($(date -u +%s) - 580) / 4 * 4 ))"
printf 'checked_until=%s\nversion=9.9.9\n' "$fix2_first" > "$sdir/state-fix2"
run_case "fix 2: history longer than one page is fully judged" 0 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=every FAKE_EVERY_SPAN=600 \
  ALCOVE_SUITE_DEPLOYED_AT="$(( $(date -u +%s) - 3600 ))" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-fix2"
assert_in "fix 2: passes" "REPORT: PASS schedule-survives"
if [ "$(bulk_total)" -ge 145 ]; then
  ok "fix 2: the whole history pruned in bulk ($(bulk_total))"
else
  bad "fix 2: history pruned: $(bulk_total) of ~150 in $events"
fi
kill "$fake_pid" 2>/dev/null

# 3. History older than the judged window is never walked: it is pruned
# in bulk instead, so a quiet week costs a handful of requests, and a
# missed slot from before the window cannot block this release.
fix3_first="$(( ($(date -u +%s) - 580) / 4 * 4 ))"
printf 'checked_until=%s\nversion=9.9.9\n' "$fix3_first" > "$sdir/state-fix3"
run_case "fix 3: a quiet week is judged in a bounded window" 0 \
  "${SCHED_ENV[@]}" \
  ALCOVE_SUITE_JUDGE_WINDOW=20 FAKE_SCHEDULE_MODE=every FAKE_EVERY_SPAN=600 \
  ALCOVE_SUITE_DEPLOYED_AT="$(( $(date -u +%s) - 3600 ))" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-fix3"
assert_in "fix 3: passes" "REPORT: PASS schedule-survives"
if [ "$(bulk_total)" -ge 95 ]; then
  ok "fix 3: pre-window history pruned in bulk ($(bulk_total))"
else
  bad "fix 3: pre-window history pruned: $(bulk_total) of ~150 in $events"
fi
kill "$fake_pid" 2>/dev/null

# 4. A missed slot from before the window does not block the release:
# only slots inside the window are this version's to answer for. The
# release crossing (the state carries another version) must still verify
# the run that was in flight across the replacement.
fix4_hole="$(( ($(date -u +%s) - 24) / 4 * 4 ))"
printf 'checked_until=%s\nversion=9.8.8\n' "$(( ($(date -u +%s) - 40) / 4 * 4 ))" > "$sdir/state-fix4a"
run_case "fix 4: a missed slot before the window does not block the release" 0 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=every FAKE_FIXTURE_RUN_HOLD=5 \
  FAKE_SCHEDULE_HOLE_AT="$fix4_hole" ALCOVE_SUITE_JUDGE_WINDOW=16 \
  ALCOVE_SUITE_DEPLOYED_AT="$(date -u +%s)" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-fix4a"
assert_in "fix 4: release crossing noted" "release crossed 9.8.8 -> 9.9.9"
assert_in "fix 4: run in flight verified" "in flight across the replacement"
assert_in "fix 4: passes" "REPORT: PASS schedule-survives"
kill "$fake_pid" 2>/dev/null

# 4b. A failure must keep failing on a rerun of the same version: the
# state advances only through the last slot the walk verified, so the
# missed slot is judged again while it stays inside the window.
fix4b_hole="$(( ($(date -u +%s) - 8) / 4 * 4 ))"
printf 'checked_until=%s\nversion=9.9.9\n' "$(( fix4b_hole - 20 ))" > "$sdir/state-fix4b"
run_case "fix 4b: a missed slot fails this version" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=every \
  FAKE_SCHEDULE_HOLE_AT="$fix4b_hole" \
  ALCOVE_SUITE_DEPLOYED_AT="$(( $(date -u +%s) - 60 ))" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-fix4b"
assert_in "fix 4b: missed slot reported" "no run (missed)"
if grep -q "^checked_until=$(( fix4b_hole - 4 ))$" "$sdir/state-fix4b"; then
  ok "fix 4b: state advanced through the last verified slot"
else
  bad "fix 4b: state advanced: $(cat "$sdir/state-fix4b" 2>/dev/null)"
fi
kill "$fake_pid" 2>/dev/null

run_case "fix 4b: rerunning the same version does not wave it through" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=every \
  FAKE_SCHEDULE_HOLE_AT="$fix4b_hole" \
  ALCOVE_SUITE_DEPLOYED_AT="$(( $(date -u +%s) - 60 ))" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-fix4b"
assert_in "fix 4b rerun: still failing" "no run (missed)"
kill "$fake_pid" 2>/dev/null

# 5. A release crossing must name the run that was in flight across the
# Bridge replacement and prove it finished with its result. The hold
# keeps every run in flight well past half its slot, like the fixture.
printf 'checked_until=%s\nversion=9.8.8\n' "$(( ($(date -u +%s) - 20) / 4 * 4 ))" > "$sdir/state-fix5a"
run_case "fix 5: the release crossing verifies the run in flight" 0 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=every FAKE_FIXTURE_RUN_HOLD=12 ALCOVE_SUITE_STUCK_AFTER=30 \
  ALCOVE_SUITE_DEPLOYED_AT="$(date -u +%s)" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-fix5a"
assert_in "fix 5: crossing named" "release crossed 9.8.8 -> 9.9.9"
assert_in "fix 5: in-flight run verified" "was in flight across the replacement and finished with its result"
assert_in "fix 5: passes" "REPORT: PASS schedule-survives"
kill "$fake_pid" 2>/dev/null

# 5b. With nothing in flight across the replacement the crossing fails:
# the fixture is built so a run always is.
printf 'checked_until=%s\nversion=9.8.8\n' "$(( ($(date -u +%s) - 20) / 4 * 4 ))" > "$sdir/state-fix5b"
run_case "fix 5b: a crossing with no run in flight fails" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=every \
  ALCOVE_SUITE_DEPLOYED_AT="$(date -u +%s)" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-fix5b"
assert_in "fix 5b: no in-flight run reported" "no fixture run was in flight across the replacement"
kill "$fake_pid" 2>/dev/null

# 6. A slot is judged as soon as its count is final — its start plus the
# slack — even while the slot is still open, so a double whose second run
# lands inside the slack (a late-arriving record, like a second
# dispatch's) is caught by this very run, not the next one. The suite run
# below starts a slot early; check 7's wait for the fired run's slot to
# end puts the walk past the count-final point, and the rerun must not
# wave the double through.
fix6_b1=$(( ( $(date -u +%s) + 27 ) / 8 * 8 ))
fix6_wait=$(( fix6_b1 - 16 - $(date -u +%s) ))
[ "$fix6_wait" -gt 0 ] && sleep "$fix6_wait"
fix6_iso() { date -u -d "@$1" +%Y-%m-%dT%H:%M:%SZ; }
fix6_seeds="[$(schedule_seeds "$(( fix6_b1 - 16 ))" 8 1 | tr -d '[]'),"
fix6_seeds+=$(printf '{"id":"dddddddd-0000-4000-8000-000000000002","task_id":"eeeeeeee-0000-4000-8000-000000000002","started_at":"%s"},' "$(fix6_iso "$fix6_b1")")
fix6_seeds+=$(printf '{"id":"dddddddd-0000-4000-8000-000000000003","task_id":"eeeeeeee-0000-4000-8000-000000000003","started_at":"%s","appears_at":%s}' "$(fix6_iso "$(( fix6_b1 + 1 ))")" "$(( fix6_b1 + 1 ))")
fix6_seeds+="]"
printf 'checked_until=%s\nversion=9.9.9\n' "$(( fix6_b1 - 24 ))" > "$sdir/state-fix6"
run_case "fix 6: a late double inside the slack is caught in the same run" 1 \
  "${SCHED_ENV[@]}" \
  ALCOVE_SUITE_FIXTURE_SLOT=8 ALCOVE_SUITE_SCHEDULE_SLACK=2 \
  ALCOVE_SUITE_STUCK_AFTER=16 \
  FAKE_FIXTURE_SLOT=8 FAKE_SCHEDULE_DELAY=2 FAKE_SCHEDULE_PHASE_MAX=2 \
  FAKE_SCHEDULE_MODE=once FAKE_SEEDED_SCHEDULE_SESSIONS="$fix6_seeds" \
  ALCOVE_SUITE_DEPLOYED_AT="$(( $(date -u +%s) - 300 ))" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-fix6"
assert_in "fix 6: doubled slot reported" "slot $fix6_b1 has 2 runs, want exactly 1 (doubled)"
if grep -q "^checked_until=$(( fix6_b1 - 8 ))$" "$sdir/state-fix6"; then
  ok "fix 6: state advanced through the last verified slot"
else
  bad "fix 6: state: $(cat "$sdir/state-fix6" 2>/dev/null)"
fi
kill "$fake_pid" 2>/dev/null

run_case "fix 6: the rerun does not wave the double through" 1 \
  "${SCHED_ENV[@]}" \
  ALCOVE_SUITE_FIXTURE_SLOT=8 ALCOVE_SUITE_SCHEDULE_SLACK=2 \
  ALCOVE_SUITE_STUCK_AFTER=16 \
  FAKE_FIXTURE_SLOT=8 FAKE_SCHEDULE_DELAY=2 FAKE_SCHEDULE_PHASE_MAX=2 \
  FAKE_SCHEDULE_MODE=once FAKE_SEEDED_SCHEDULE_SESSIONS="$fix6_seeds" \
  ALCOVE_SUITE_DEPLOYED_AT="$(( $(date -u +%s) - 300 ))" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-fix6"
assert_in "fix 6 rerun: still failing" "want exactly 1 (doubled)"
kill "$fake_pid" 2>/dev/null

# --- the second review round ----------------------------------------------
#
# The follow-up review of the schedule checks: the fixture's cadence moves
# to */5 (one minute cannot work with the Bridge's 60 s tick — the fake now
# fires each slot at a random phase instead of on the boundary), a failed
# release crossing keeps the old version in the state so the rerun judges
# it again, and the survival check judges only slots from the one before
# this version's own deploy — so it requires the deploy time and skips
# without it.

# A failed crossing keeps the old version: the rerun of the same version
# must fail the same way instead of skipping the crossing check (the old
# head recorded the new version on the failed crossing, so the rerun saw
# old equal to new and waved it through).
printf 'checked_until=%s\nversion=9.8.8\n' "$(( ($(date -u +%s) - 20) / 4 * 4 ))" > "$sdir/state-x1"
run_case "crossing: no run in flight fails the release (decide)" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=every \
  ALCOVE_SUITE_DEPLOYED_AT="$(date -u +%s)" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-x1"
assert_in "crossing: no in-flight run reported" "no fixture run was in flight across the replacement"
if grep -q '^version=9.8.8$' "$sdir/state-x1"; then
  ok "crossing: state keeps the old version"
else
  bad "crossing: state keeps the old version: $(cat "$sdir/state-x1" 2>/dev/null)"
fi
kill "$fake_pid" 2>/dev/null

run_case "crossing: the rerun fails the same way (decide)" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=every \
  ALCOVE_SUITE_DEPLOYED_AT="$(date -u +%s)" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-x1"
assert_in "crossing rerun: still failing" "no fixture run was in flight across the replacement"
if grep -q '^version=9.8.8$' "$sdir/state-x1"; then
  ok "crossing rerun: the old version is still in the state"
else
  bad "crossing rerun: the old version is still in the state: $(cat "$sdir/state-x1" 2>/dev/null)"
fi
kill "$fake_pid" 2>/dev/null

# A missed slot from before this version's own deploy does not block the
# release: the walk judges only slots from the one before the deploy
# onward, so a fix released inside the judged window is not held to the
# very slot it fixes.
printf 'checked_until=%s\nversion=9.9.9\n' "$(( ($(date -u +%s) - 60) / 4 * 4 ))" > "$sdir/state-x2"
run_case "deploy floor: a missed slot before the deploy is forgiven" 0 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=every \
  FAKE_SCHEDULE_HOLE_AT="$(( ($(date -u +%s) - 16) / 4 * 4 ))" \
  ALCOVE_SUITE_DEPLOYED_AT="$(( $(date -u +%s) - 2 ))" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-x2"
assert_in "deploy floor: passes" "REPORT: PASS schedule-survives"
assert_not_in "deploy floor: the pre-deploy hole is not judged" "no run (missed)"
kill "$fake_pid" 2>/dev/null

# Without the deploy time the survival check is SKIPped, not judged: slots
# cannot be attributed to a version without it. The runner change that
# turns the checks on must pass ALCOVE_SUITE_DEPLOYED_AT in the same
# change.
printf 'checked_until=%s\nversion=9.9.9\n' "$(( ($(date -u +%s) - 60) / 4 * 4 ))" > "$sdir/state-x3"
run_case "deploy time: missing ALCOVE_SUITE_DEPLOYED_AT skips the survival check" 0 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-x3"
assert_in "no deploy time: skipped" "REPORT: SKIP schedule-survives"
assert_in "no deploy time: wording" "no deploy time recorded"
assert_in "no deploy time: summary" "staging-work checks: 12 passed, 0 failed, 7 skipped"
kill "$fake_pid" 2>/dev/null

# --- the third review round -----------------------------------------------
#
# A slot's count is final once its start plus the dispatch slack has
# passed, not its whole length, and the survival check waits for the
# deploy's own slot and the one after it to reach that point before
# judging. The suite starts about a minute after a real deploy; here the
# deploy is "now" and the suite runs at once, so the check's own wait
# plays the part of that minute. Those two slots are exactly the ones a
# release can miss or double, so they must fail this release's own run
# instead of being forgiven by the next release. A run still in flight
# in a judged slot is fine: it counts as the slot's one run.

# (a) A missed slot at the deploy: the deploy's own slot never fires.
dep_fresh="$(date -u +%s)"
dep_slot="$(( dep_fresh / 4 * 4 ))"
printf 'checked_until=%s\nversion=9.9.9\n' "$(( dep_fresh - 64 ))" > "$sdir/state-dm"
run_case "deploy: a missed slot at the deploy fails the release" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=every \
  FAKE_SCHEDULE_HOLE_AT="$dep_slot" \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_fresh" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-dm"
assert_in "deploy: missed slot reported" "no run (missed)"
if grep -qF "slot $dep_slot has no run" "$out"; then
  ok "deploy: the missed slot is the deploy's own"
else
  bad "deploy: the missed slot is the deploy's own: no fail line for slot $dep_slot in $out"
fi
kill "$fake_pid" 2>/dev/null

# (b) A doubled slot at the deploy: the deploy's own slot fires twice.
dep_fresh="$(date -u +%s)"
dep_slot="$(( dep_fresh / 4 * 4 ))"
printf 'checked_until=%s\nversion=9.9.9\n' "$(( dep_fresh - 64 ))" > "$sdir/state-dd"
run_case "deploy: a doubled slot at the deploy fails the release" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=every \
  FAKE_DOUBLE_AT="$dep_slot" \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_fresh" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-dd"
assert_in "deploy: doubled slot reported" "want exactly 1 (doubled)"
if grep -qF "slot $dep_slot has 2 runs" "$out"; then
  ok "deploy: the doubled slot is the deploy's own"
else
  bad "deploy: the doubled slot is the deploy's own: no fail line for slot $dep_slot in $out"
fi
kill "$fake_pid" 2>/dev/null

# A run still in flight in the deploy's own slot is not a failure: the
# slot's count is final and its one run is counted, whatever its state —
# the stuck-after rule, not the release, judges it later.
dep_fresh="$(date -u +%s)"
printf 'checked_until=%s\nversion=9.9.9\n' "$(( dep_fresh - 64 ))" > "$sdir/state-dr"
run_case "deploy: a run still going in the deploy's slot passes" 0 \
  "${SCHED_ENV[@]}" \
  ALCOVE_SUITE_STUCK_AFTER=30 \
  FAKE_SCHEDULE_MODE=every FAKE_FIXTURE_RUN_HOLD=9 \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_fresh" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-dr"
assert_in "deploy: run in flight passes" "REPORT: PASS schedule-survives"
kill "$fake_pid" 2>/dev/null

# --- lines 9 and 10: timeout, failure, transcripts --------------------------
#
# The fake serves the two fixture dispatches; each broken thing the
# checks guard gets its own red test. Every case keeps the schedule
# settings (the fixture agents come from the same fixture repository), so
# the schedule checks pass in front and the failures below are theirs.

run_case "line 9/10: full pass (decide)" 0 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l9a"
assert_in  "line 9: pass reported" "REPORT: PASS timeout-failure"
assert_in  "line 9: wording" "recorded as timeout"
assert_in  "line 9: duration reported" "the timeout run lasted"
assert_in  "line 9: no exit code note" "no exit code in the record"
assert_in  "line 10: pass reported" "REPORT: PASS transcripts"
assert_in  "line 10: wording" "read after sign-out and re-sign-in"
assert_in  "line 3: pass reported" "REPORT: PASS executable-run"
assert_in  "line 9/10: both dispatched" '"event": "agent-run"' "$events"
assert_in  "line 9/10: re-signed-in" '"event": "login-ok"' "$events"
# The second login must have happened before the transcript reads: at
# least two logins in the event log.
logins_total="$(grep -c '"event": "login-ok"' "$events")"
if [ "$logins_total" -ge 2 ]; then
  ok "line 10: transcripts read after a fresh sign-in"
else
  bad "line 10: transcripts read after a fresh sign-in: $logins_total logins in $events"
fi
# The line-3/9 sessions were deleted by the check that owned them (not
# left for the final cleanup): every agent-run session is deleted with
# action=delete.
agent_run_ids="$(grep -o '"event": "agent-run", "agent": "[^"]*", "id": "[^"]*"' "$events" | grep -o '[0-9a-f-]\{36\}"$' | tr -d '"')"
deleted_ids="$(grep '"event": "delete"' "$events" | grep -o '[0-9a-f-]\{36\}' | sort -u)"
missing_deleted=0
for arid in $agent_run_ids; do
  printf '%s\n' "$deleted_ids" | grep -q "$arid" || missing_deleted=1
done
if [ "$missing_deleted" = "0" ]; then
  ok "line 9/10: both fixture runs deleted by the check"
else
  bad "line 9/10: both fixture runs deleted by the check: $agent_run_ids vs $deleted_ids"
fi
kill "$fake_pid" 2>/dev/null

# v0.63.26 proved lines 9 and 10 on the real staging, so both are off
# the report-only list and their failures decide again: exit 1, no tag,
# and the check after a failed line 9 never runs.
run_case "line 9: timeout recorded as error fails" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_TIMEOUT_RECORDS=error \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l9b"
assert_in  "wrong timeout state: reported" "REPORT: FAIL timeout-failure"
assert_not_in "wrong timeout state: no report-only tag on the check" "REPORT: FAIL timeout-failure (report only)"
assert_not_in "wrong timeout state: no report-only tag on the helper" "report only): session"
assert_in  "wrong timeout state: wording" "recorded 'error', want 'timeout'"
assert_not_in "wrong timeout state: no report-only summary" "report-only checks"
assert_not_in "wrong timeout state: later check did not run" "REPORT: PASS transcripts"
assert_not_in "wrong timeout state: later check did not skip either" "REPORT: SKIP transcripts"
# The cut-off run was still cleaned up by the always-run cleanup.
assert_in  "wrong timeout state: run cleaned up" '"event": "delete"' "$events"
kill "$fake_pid" 2>/dev/null

run_case "line 9: timeout recorded as completed fails" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_TIMEOUT_RECORDS=completed \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l9c"
assert_in  "completed timeout: reported" "REPORT: FAIL timeout-failure"
assert_not_in "completed timeout: no report-only tag" "REPORT: FAIL timeout-failure (report only)"
kill "$fake_pid" 2>/dev/null

run_case "line 9: fail run recorded completed fails" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_FAIL_RECORDS=completed \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l9d"
assert_in  "fail as completed: reported" "REPORT: FAIL timeout-failure"
assert_not_in "fail as completed: no report-only tag" "REPORT: FAIL timeout-failure (report only)"
assert_in  "fail as completed: wording" "recorded 'completed', want 'error'"
assert_not_in "fail as completed: later check did not run" "REPORT: PASS transcripts"
kill "$fake_pid" 2>/dev/null

run_case "line 9: wrong exit code fails" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_FAIL_EXIT=0 \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l9e"
assert_in  "wrong exit code: reported" "REPORT: FAIL timeout-failure"
assert_not_in "wrong exit code: no report-only tag" "REPORT: FAIL timeout-failure (report only)"
assert_in  "wrong exit code: wording" "exit code"
kill "$fake_pid" 2>/dev/null

run_case "line 10: transcript 404 after sign-out fails" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_TRANSCRIPT_AFTER=gone \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l10a"
assert_in  "transcript gone: reported" "REPORT: FAIL transcripts"
assert_not_in "transcript gone: no report-only tag on the check" "REPORT: FAIL transcripts (report only)"
assert_in  "transcript gone: wording" "transcript endpoint for"
# The failure decides, but the always-run cleanup still removed what it
# could reach.
assert_in  "transcript gone: runs cleaned up" '"event": "delete"' "$events"
kill "$fake_pid" 2>/dev/null

run_case "line 10: transcript empty after sign-out fails" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_TRANSCRIPT_AFTER=empty \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l10b"
assert_in  "transcript empty: reported" "REPORT: FAIL transcripts"
assert_not_in "transcript empty: no report-only tag" "REPORT: FAIL transcripts (report only)"
assert_in  "transcript empty: wording" "carries no marker line"
kill "$fake_pid" 2>/dev/null

# Two swapped transcripts must fail: check 9 passes on its reads (before
# the sign-out), and check 10 catches each run wearing the other's marker.
run_case "line 10: swapped transcripts fail" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_TRANSCRIPT_SWAP=1 \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l10d"
assert_in  "swapped: check 9 passed before the swap" "REPORT: PASS timeout-failure"
assert_in  "swapped: reported" "REPORT: FAIL transcripts"
assert_not_in "swapped: no report-only tag" "REPORT: FAIL transcripts (report only)"
assert_in  "swapped: wording" "carries no marker line"
kill "$fake_pid" 2>/dev/null

run_case "line 9/10: failures decide nothing in report mode" 0 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_TIMEOUT_RECORDS=error \
  ALCOVE_SUITE_MODE=report \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l10c"
assert_in  "report mode: failure reported only" "REPORT: FAIL timeout-failure"
kill "$fake_pid" 2>/dev/null

# The dispatch failure decides now: exit 1, and the checks after line 9
# never run.
run_case "line 9: fixture definition missing fails" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_HIDE_AGENT_DEFS=1 \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l9f"
assert_in  "no definitions: reported" "REPORT: FAIL timeout-failure"
assert_not_in "no definitions: no report-only tag" "REPORT: FAIL timeout-failure (report only)"
assert_in  "no definitions: wording" "dispatching"
assert_not_in "no definitions: later check did not skip" "REPORT: SKIP transcripts"
assert_not_in "no definitions: exec check did not run" "REPORT: FAIL executable-run"
kill "$fake_pid" 2>/dev/null

# A failure of a check NOT on the report-only list still exits 1, and its
# FAIL line carries no report-only tag: the list relaxes only the checks
# named on it. A broken line-9 fixture rides along in the same run (the
# suite never reaches it: the deciding failure ends the run first).
printf 'checked_until=%s\nversion=9.9.9\n' "$(( ($(date -u +%s) - 60) / 4 * 4 ))" > "$sdir/state-l9g"
run_case "line 9/10: a check not on the list still exits 1" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=every \
  FAKE_SCHEDULE_HOLE_AT="$(( ($(date -u +%s) - 8) / 4 * 4 ))" \
  FAKE_TIMEOUT_RECORDS=error \
  ALCOVE_SUITE_DEPLOYED_AT="$(( $(date -u +%s) - 60 ))" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l9g"
assert_in  "not on the list: missed slot reported" "REPORT: FAIL schedule-survives"
assert_not_in "not on the list: no report-only tag on it" "REPORT: FAIL schedule-survives (report only)"
kill "$fake_pid" 2>/dev/null

# The override works both ways: putting a decided check back on the
# list restores report-only behaviour for it — exit 0, tagged FAIL
# lines, summary, and the check after it still runs. The exec check
# stays report only by default, so it rides along tagged too.
run_case "line 9 back on the list: a wrong timeout state reports only" 0 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_TIMEOUT_RECORDS=error \
  ALCOVE_SUITE_REPORT_ONLY="timeout-failure executable-run" \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l9h"
assert_in  "back on the list: reported" "REPORT: FAIL timeout-failure"
assert_in  "back on the list: report-only tag" "REPORT: FAIL timeout-failure (report only)"
assert_in  "back on the list: report-only summary" "report-only checks: 1 failed"
assert_in  "back on the list: later check still ran" "REPORT: PASS transcripts"
kill "$fake_pid" 2>/dev/null

# Lines 9 and 10 are off the list now, so a fixture run that cannot be
# deleted blocks the release through check 10's own delete: exit 1,
# untagged, the deciding cleanup reports it too, and the exec check
# after it never runs.
run_case "line 9/10: a fixture delete failure decides" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_AGENT_DELETE_FAIL=1 \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l10e"
assert_in  "delete fail: check 10 reported" "REPORT: FAIL transcripts"
assert_not_in "delete fail: no report-only tag on check 10" "REPORT: FAIL transcripts (report only)"
assert_in  "delete fail: check 10 saw the 500" "delete of"
assert_in  "delete fail: cleanup reported" "REPORT: FAIL cleanup"
assert_not_in "delete fail: cleanup is not report only" "not removed (report only"
assert_not_in "delete fail: no report-only summary" "report-only checks"
assert_not_in "delete fail: exec check did not run" "REPORT: FAIL executable-run"
kill "$fake_pid" 2>/dev/null

# --- line 3: a run from a downloaded executable, with args and env ---------
#
# The exec fixture dispatch goes through the same endpoint; the knobs
# break what the check guards: a wrong recorded state, an executable
# that never saw its args, one that never saw its env, and the check
# coming off the list.

run_case "line 3: exec run recorded as error fails" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_EXEC_RECORDS=error \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l3a"
assert_in  "exec wrong state: reported" "REPORT: FAIL executable-run"
assert_not_in "exec wrong state: no report-only tag" "REPORT: FAIL executable-run (report only)"
assert_in  "exec wrong state: wording" "recorded 'error', want 'completed'"
# The failure detail: the recorded state and exit code, plus the transcript
# and proxy-log tails, all printed before finish() deletes the failed run.
assert_in  "exec wrong state: recorded state in detail" "FAIL-DETAIL executable-run: session"
assert_in  "exec wrong state: state and exit code" "\"status\":\"error\" \"exit_code\":0"
assert_in  "exec wrong state: transcript tail in detail" "FAIL-DETAIL executable-run: transcript tail of"
assert_in  "exec wrong state: transcript tail content" "ALCOVE-SUITE-EXEC-FIXTURE"
assert_in  "exec wrong state: proxy-log tail in detail" "FAIL-DETAIL executable-run: proxy-log tail of"
assert_in  "exec wrong state: proxy-log tail content" '"decision":"allow"'
kill "$fake_pid" 2>/dev/null

run_case "line 3: transcript without the args fails" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_EXEC_TRANSCRIPT=no-args \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l3b"
assert_in  "no args: reported" "REPORT: FAIL executable-run"
assert_not_in "no args: no report-only tag" "REPORT: FAIL executable-run (report only)"
assert_in  "no args: wording" "lacks 'ALCOVE-SUITE-EXEC-FIXTURE arg: --marker'"
kill "$fake_pid" 2>/dev/null

run_case "line 3: transcript without the env fails" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_EXEC_TRANSCRIPT=no-env \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l3c"
assert_in  "no env: reported" "REPORT: FAIL executable-run"
assert_not_in "no env: no report-only tag" "REPORT: FAIL executable-run (report only)"
assert_in  "no env: wording" "lacks 'ALCOVE-SUITE-EXEC-FIXTURE env: ALCOVE_SUITE_FIXTURE_ENV=alcove-suite-exec-env-marker'"
kill "$fake_pid" 2>/dev/null

# A completed run that records a non-zero exit code fails the check the
# same deciding way: the fake serves "completed" with exit code 9.
run_case "line 3: exec run completed with exit code 9 fails" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_EXEC_EXIT=9 \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l3e"
assert_in  "exec exit code: reported" "REPORT: FAIL executable-run"
assert_not_in "exec exit code: no report-only tag" "REPORT: FAIL executable-run (report only)"
assert_in  "exec exit code: wording" "exit code \"exit_code\":9, want 0"
kill "$fake_pid" 2>/dev/null

# A detail that 404s after the run finished: the wait saw the terminal
# state once, then the verify read is refused, and the check fails.
run_case "line 3: detail gone after the run finished fails" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_EXEC_DETAIL=gone \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l3f"
assert_in  "exec detail gone: reported" "REPORT: FAIL executable-run"
assert_not_in "exec detail gone: no report-only tag" "REPORT: FAIL executable-run (report only)"
assert_in  "exec detail gone: helper wording" "detail of"
assert_in  "exec detail gone: helper wording 2" "returned 404: {\"error\":\"session not found\"}"
kill "$fake_pid" 2>/dev/null

# Off the list the same wrong state decides: exit 1, no report-only tag
# on the exec FAIL lines, and the always-run cleanup still removed the
# run (the suite never deleted it in the check).
run_case "line 3 off the list: a wrong exec state decides" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_EXEC_RECORDS=error \
  ALCOVE_SUITE_REPORT_ONLY="timeout-failure transcripts" \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l3d"
assert_in  "exec off the list: reported" "REPORT: FAIL executable-run"
assert_not_in "exec off the list: no tag on the check" "REPORT: FAIL executable-run (report only)"
assert_not_in "exec off the list: no tag on the helper" "report only): session"
assert_in  "exec off the list: run still cleaned up" '"event": "delete"' "$events"
kill "$fake_pid" 2>/dev/null

# --- line 4: credentials reach the run --------------------------------------
#
# The stored-credential check creates its dummy credential through the
# API before dispatching, so a refused create, a transcript without the
# value, a leftover credential from a failed pass, and the check being
# off the list are all provable red. The check decides (it passed on the
# real staging), so its failures exit 1 with no report-only tag. The k8s-secret variant runs only
# with the runner's settings, and a wrong value in the key fails it.

run_case "line 4: refused credential create fails" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_CRED_CREATE_FAIL=500 \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l4a"
assert_in  "cred create fail: reported" "REPORT: FAIL credential-run"
assert_not_in "cred create fail: no report-only tag" "REPORT: FAIL credential-run (report only)"
assert_in  "cred create fail: wording" "creating the test credential returned 500"
assert_not_in "cred create fail: no report-only summary" "report-only checks: 1 failed"
assert_not_in "cred create fail: no run dispatched" '"event": "agent-run", "agent": "alcove-suite-cred-fixture"' "$events"
kill "$fake_pid" 2>/dev/null

run_case "line 4: transcript without the credential value fails" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_CRED_TRANSCRIPT=no-cred \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l4b"
assert_in  "no cred value: reported" "REPORT: FAIL credential-run"
assert_not_in "no cred value: no report-only tag" "REPORT: FAIL credential-run (report only)"
assert_in  "no cred value: wording" "env: ALCOVE_SUITE_STORED_CREDENTIAL=alcove-suite-cred-"
assert_in  "no cred value: wording 2" "(the stored credential did not reach the run)"
assert_in  "no cred value: cred still cleaned up" '"event": "cred-delete"' "$events"
kill "$fake_pid" 2>/dev/null

# A leftover credential of the suite's own name from a failed pass: the
# check must delete it before creating its own, and still pass.
run_case "line 4: leftover credential removed first" 0 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_CRED_LEFTOVER=1 \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l4c"
assert_in  "leftover: check passed anyway" "REPORT: PASS credential-run"
assert_in  "leftover: deleted" '"event": "cred-delete", "id": "66666666-6666-6666-6666-666666666666"' "$events"
assert_in  "leftover: new cred created after" '"event": "cred-create"' "$events"
kill "$fake_pid" 2>/dev/null

# Off the list the same wrong state decides: exit 1, no report-only tag
# on the cred FAIL lines, and finish() still removed the run and the
# credential the failed pass left behind.
run_case "line 4 off the list: a wrong cred state decides" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_CRED_RECORDS=error \
  ALCOVE_SUITE_REPORT_ONLY="executable-run k8s-cred-run" \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l4d"
assert_in  "cred off the list: reported" "REPORT: FAIL credential-run"
assert_not_in "cred off the list: no tag on the check" "REPORT: FAIL credential-run (report only)"
assert_in  "cred off the list: run still cleaned up" '"event": "delete"' "$events"
assert_in  "cred off the list: credential still cleaned up" '"event": "cred-delete"' "$events"
kill "$fake_pid" 2>/dev/null

# The k8s-secret variant with the runner's settings: the check runs, the
# transcript carries exactly the expected value, and the run is deleted.
run_case "line 4: k8s-secret credential reaches the run" 0 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once \
  ALCOVE_SUITE_K8S_SECRET_REF="alcove-suite-test-key/alcove-suite-k8s-cred" \
  ALCOVE_SUITE_K8S_CREDENTIAL_VALUE="alcove-suite-k8s-expected" \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l4e"
assert_in  "k8s: check passed" "REPORT: PASS k8s-cred-run"
assert_in  "k8s: full summary" "REPORT: staging-work checks: 14 passed, 0 failed, 5 skipped"
assert_in  "k8s: run deleted" '"event": "delete"' "$events"
kill "$fake_pid" 2>/dev/null

# A secret key holding something else than the runner was told: the
# transcript's value does not match and the check fails. k8s-cred-run
# came off the report-only default with the goal 11/15 split (it SKIPs
# while its settings are unset), so its failures decide: exit 1, no tag.
run_case "line 4: wrong k8s-secret value fails" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_K8S_CRED_TRANSCRIPT=wrong \
  ALCOVE_SUITE_K8S_SECRET_REF="alcove-suite-test-key/alcove-suite-k8s-cred" \
  ALCOVE_SUITE_K8S_CREDENTIAL_VALUE="alcove-suite-k8s-expected" \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l4f"
assert_in  "k8s wrong value: reported" "REPORT: FAIL k8s-cred-run"
assert_not_in "k8s wrong value: no report-only tag" "REPORT: FAIL k8s-cred-run (report only)"
assert_in  "k8s wrong value: wording" "env: ALCOVE_SUITE_K8S_CREDENTIAL=alcove-suite-k8s-expected"
assert_in  "k8s wrong value: wording 2" "(the secret key did not reach the run)"
kill "$fake_pid" 2>/dev/null

# --- line 5: direct_outbound and a model call through the Gate -------------
#
# Both new checks ride the SCHED_ENV fixture-repo settings (the outbound
# agent comes from the same fixture repository). The model-call check also
# needs ALCOVE_SUITE_MODEL_CREDENTIAL to name a provisioned credential
# (goal line 4); without it the check SKIPs, which the schedule cases
# above already assert. The outbound check decides (it passed on the
# real staging in the v0.63.30 run; the deliberate-drill condition was
# reverted by this pull request and the deciding move stays), so its
# failure below exits 1 with no tag; the model-call check decides too
# (it runs for real with the model settings, from its first release,
# per the goal's criterion 1), so its failures below also exit 1 with
# no tag.

run_case "line 5: outbound pass (decide)" 0 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l5a"
assert_in  "outbound: pass reported" "REPORT: PASS outbound"
assert_in  "outbound: wording" "fetched a public endpoint (200)"
assert_in  "outbound: dispatched" '"event": "agent-run", "agent": "alcove-suite-outbound-fixture"' "$events"
assert_in  "outbound: deleted" '"event": "delete"' "$events"
kill "$fake_pid" 2>/dev/null

# A status that is not 2xx or 3xx fails the check, and the check now
# decides: exit 1, no report-only tag.
run_case "line 5: a blocked fetch fails the outbound check" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_OUTBOUND_STATUS=404 \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l5b"
assert_in  "outbound 404: reported" "REPORT: FAIL outbound"
assert_not_in "outbound 404: no report-only tag" "REPORT: FAIL outbound (report only)"
assert_in  "outbound 404: wording" "returned HTTP 404"
kill "$fake_pid" 2>/dev/null

# The model call, with a credential named: completed with the marker in
# the transcript and the model call's own proxy-log entry passes; the
# credential name never appears in the output (it is only a name, but
# the assertion keeps it that way).
run_case "line 5: model-call pass (decide)" 0 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once \
  ALCOVE_SUITE_MODEL_CREDENTIAL=alcove-suite-model-test \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l5c"
assert_in  "model: pass reported" "REPORT: PASS model-call"
assert_in  "model: wording" "through the Gate (run result and proxy log agree"
assert_in  "model: upstream status in the pass wording" "upstream status 200"
assert_in  "model: dispatched" '"event": "agent-run", "agent": "alcove-suite-model-fixture"' "$events"
kill "$fake_pid" 2>/dev/null

# The model call's entry must carry the upstream's own response status
# (goal 6): an entry without upstream_status_code — the pre-goal-6 Gate
# that logged only its own 200 — fails the model check the same
# deciding way as an empty log.
run_case "line 5: an entry without the upstream status fails the model check" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_PROXY_LOG=no-upstream \
  ALCOVE_SUITE_MODEL_CREDENTIAL=alcove-suite-model-test \
  ALCOVE_SUITE_MODEL_LOG_WAIT=2 \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l5c2"
assert_in  "model no upstream: reported" "REPORT: FAIL model-call"
assert_not_in "model no upstream: no report-only tag" "REPORT: FAIL model-call (report only)"
assert_in  "model no upstream: what was looked for" "upstream_status_code 200"
assert_in  "model no upstream: masked body printed" 'proxy_log'
kill "$fake_pid" 2>/dev/null

# An empty proxy log with a completed run means the call bypassed the
# Gate: exactly what the check exists to catch. The check polls for
# ALCOVE_SUITE_MODEL_LOG_WAIT seconds (shrunk here), then fails saying
# how long it waited and printing the masked log, so the empty case and
# the wrong-shape case below can be told apart. It decides, so exit 1,
# no report-only tag.
run_case "line 5: an empty proxy log fails the model check" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_PROXY_LOG=empty \
  ALCOVE_SUITE_MODEL_CREDENTIAL=alcove-suite-model-test \
  ALCOVE_SUITE_MODEL_LOG_WAIT=2 \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l5d"
assert_in  "model empty log: reported" "REPORT: FAIL model-call"
assert_not_in "model empty log: no report-only tag" "REPORT: FAIL model-call (report only)"
assert_in  "model empty log: waited said" "after 2s"
assert_in  "model empty log: what was looked for" "no model-call entry"
assert_in  "model empty log: masked body printed" 'proxy_log'
kill "$fake_pid" 2>/dev/null

# A proxy log with only an unrelated entry (a GitHub fetch the run also
# made) must not pass: the check looks for the model call's own entry.
run_case "line 5: an unrelated proxy-log entry fails the model check" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_PROXY_LOG=unrelated \
  ALCOVE_SUITE_MODEL_CREDENTIAL=alcove-suite-model-test \
  ALCOVE_SUITE_MODEL_LOG_WAIT=2 \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l5d2"
assert_in  "model unrelated: reported" "REPORT: FAIL model-call"
assert_not_in "model unrelated: no report-only tag" "REPORT: FAIL model-call (report only)"
assert_in  "model unrelated: masked body printed" '"service":"github"'
kill "$fake_pid" 2>/dev/null

# A late proxy-log entry passes: the Gate flushes every 5 s, so the
# entry can land a few reads after the run finished, and the check
# polls instead of reading once.
run_case "line 5: a late proxy-log entry still passes the model check" 0 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_PROXY_LOG=late \
  ALCOVE_SUITE_MODEL_CREDENTIAL=alcove-suite-model-test \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l5d3"
assert_in  "model late entry: pass reported" "REPORT: PASS model-call"
kill "$fake_pid" 2>/dev/null

# A model answer without the marker line fails the check, deciding. The
# run's prompt carries the marker (the fake serves the real prompt in
# the session detail, like the real Bridge), so this case also proves
# the check reads the transcript endpoint, never the prompt-bearing
# detail body.
run_case "line 5: a missing marker fails the model check" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_MODEL_TRANSCRIPT=no-marker \
  ALCOVE_SUITE_MODEL_CREDENTIAL=alcove-suite-model-test \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l5e"
assert_in  "model no marker: reported" "REPORT: FAIL model-call"
assert_not_in "model no marker: no report-only tag" "REPORT: FAIL model-call (report only)"
# Same rule on the model check: a completed run missing its marker names
# the missing proof and dumps the masked FAIL-DETAIL before the delete.
assert_in  "model no marker: missing proofs named" "missing proofs"
assert_in  "model no marker: detail dumped before delete" "FAIL-DETAIL model-call:"
kill "$fake_pid" 2>/dev/null

# Back on the list through the override, the same empty proxy log is a
# report-only failure again: exit 0, tagged, counted on the report-only
# summary line.
run_case "line 5 back on the list: an empty proxy log reports only" 0 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_PROXY_LOG=empty \
  ALCOVE_SUITE_MODEL_CREDENTIAL=alcove-suite-model-test \
  ALCOVE_SUITE_MODEL_LOG_WAIT=2 \
  ALCOVE_SUITE_REPORT_ONLY="model-call" \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l5f"
assert_in  "model back on list: reported" "REPORT: FAIL model-call"
assert_in  "model back on list: report-only tag" "REPORT: FAIL model-call (report only)"
assert_in  "model back on list: report-only summary" "report-only checks: 1 failed"
kill "$fake_pid" 2>/dev/null

# --- line 5b: the upstream refusal in the proxy log (goal 6) -------------
#
# The refusal fixture is a prompt agent pinned to a model no provider
# serves: its call is refused upstream with the provider's 404, the run
# fails, and the check proves the proxy-log entry carries that upstream
# status. It came off the report-only list after v0.63.39 and v0.63.40
# passed it on the real staging (goal 13's first staging-tests change),
# so its failures below decide the exit code; the last case proves the
# list still catches it through the override.

# The pass route: the run records an error and the entry carries the
# provider's 404 as its upstream status.
run_case "line 5b: refusal pass" 0 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once \
  ALCOVE_SUITE_MODEL_CREDENTIAL=alcove-suite-model-test \
  ALCOVE_SUITE_MODEL_LOG_WAIT=2 \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l5g"
assert_in  "refusal: pass reported" "REPORT: PASS model-refusal"
assert_in  "refusal: wording" "refused upstream (the proxy log carries the provider's 404)"
assert_in  "refusal: dispatched" '"event": "agent-run", "agent": "alcove-suite-model-refusal-fixture"' "$events"
assert_in  "refusal: deleted" '"event": "delete"' "$events"
kill "$fake_pid" 2>/dev/null

# An entry without the upstream status — the pre-goal-6 Gate that logged
# only its own answer — fails the check, and now decides.
run_case "line 5b: an entry without the upstream status decides" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_REFUSAL_LOG=no-upstream \
  ALCOVE_SUITE_MODEL_CREDENTIAL=alcove-suite-model-test \
  ALCOVE_SUITE_MODEL_LOG_WAIT=2 \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l5h"
assert_in  "refusal no upstream: reported" "REPORT: FAIL model-refusal"
assert_not_in "refusal no upstream: no report-only tag" "REPORT: FAIL model-refusal (report only)"
assert_in  "refusal no upstream: what was looked for" "upstream_status_code 404"
assert_in  "refusal no upstream: detail dumped" "FAIL-DETAIL model-refusal:"
kill "$fake_pid" 2>/dev/null

# An empty refusal log fails the check the same deciding way.
run_case "line 5b: an empty refusal log decides" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_REFUSAL_LOG=empty \
  ALCOVE_SUITE_MODEL_CREDENTIAL=alcove-suite-model-test \
  ALCOVE_SUITE_MODEL_LOG_WAIT=2 \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l5i"
assert_in  "refusal empty: reported" "REPORT: FAIL model-refusal"
assert_not_in "refusal empty: no report-only tag" "REPORT: FAIL model-refusal (report only)"
assert_in  "refusal empty: what was looked for" "no model-call entry with upstream_status_code 404"
kill "$fake_pid" 2>/dev/null

# A run that completed means the provider never refused the call, so
# the refusal check fails on the run's own state.
run_case "line 5b: a completed run decides" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_REFUSAL_RECORDS=completed \
  ALCOVE_SUITE_MODEL_CREDENTIAL=alcove-suite-model-test \
  ALCOVE_SUITE_MODEL_LOG_WAIT=2 \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l5j"
assert_in  "refusal completed: reported" "REPORT: FAIL model-refusal"
assert_not_in "refusal completed: no report-only tag" "REPORT: FAIL model-refusal (report only)"
assert_in  "refusal completed: wording" "the run completed, so the provider never refused"
kill "$fake_pid" 2>/dev/null

# Back on the list through the override, the same missing upstream
# status is a report-only failure again: exit 0, tagged.
run_case "line 5b back on the list: a missing upstream status reports only" 0 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_REFUSAL_LOG=no-upstream \
  ALCOVE_SUITE_MODEL_CREDENTIAL=alcove-suite-model-test \
  ALCOVE_SUITE_MODEL_LOG_WAIT=2 \
  ALCOVE_SUITE_REPORT_ONLY="model-refusal" \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l5k"
assert_in  "refusal back on list: reported" "REPORT: FAIL model-refusal (report only)"
kill "$fake_pid" 2>/dev/null

# --- line 8: a prompt agent in a dev container with a repo group ------------
#
# The fixture's command lines must be valid shell before anything else
# runs them: bash -n every command line in the prompt block. The CI
# dev-container job runs the exec command unchanged against the real
# dev image; here only the syntax is proven, cheaply, on every run.
fixture_cmds="$(awk '/^prompt: \|/ {f=1; next} f && /^[^ ]/ {exit} f && /^ +(curl|for) /' \
  "$here/fixtures/.alcove/agents/staging-suite-prompt.yml" | sed 's/^ *//')"
if [ -z "$fixture_cmds" ]; then
  bad "fixture commands: none found in the prompt fixture's prompt block"
else
  while IFS= read -r c; do
    if bash -n <<< "$c" 2>/dev/null; then
      ok "fixture command is valid shell: ${c%% *}"
    else
      bad "fixture command is not valid shell: $c"
    fi
  done <<< "$fixture_cmds"
fi

# The prompt fixture's answer must carry the start/done markers, the
# group repo's README head (the checkout proof) and the dev container's
# os-release ID line (the dev-container proof: a value the prompt never
# names). It needs the model credential like the model-call check, and
# decides like it: it runs for real with the model settings, from its
# first release, per the goal's criterion 1.

run_case "line 8: dev-container-run pass (decide)" 0 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once \
  ALCOVE_SUITE_MODEL_CREDENTIAL=alcove-suite-model-test \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l8a"
assert_in  "prompt: pass reported" "REPORT: PASS dev-container-run"
assert_in  "prompt: wording" "ran in its dev container with the repo group's repository"
assert_in  "prompt: dispatched" '"event": "agent-run", "agent": "alcove-suite-prompt-fixture"' "$events"
assert_in  "prompt: deleted" '"event": "delete"' "$events"
kill "$fake_pid" 2>/dev/null

# An answer without the README line means the repo group never reached
# the run; the check fails and decides.
run_case "line 8: a missing repo proof fails the check" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_PROMPT_TRANSCRIPT=no-repo \
  ALCOVE_SUITE_MODEL_CREDENTIAL=alcove-suite-model-test \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l8b"
assert_in  "prompt no repo: reported" "REPORT: FAIL dev-container-run"
assert_not_in "prompt no repo: no report-only tag" "REPORT: FAIL dev-container-run (report only)"
assert_in  "prompt no repo: wording" "repo-group README proof"
# A completed run missing a proof names each missing proof and dumps the
# masked FAIL-DETAIL itself, before the delete makes the run unreadable
# (finish() prints FAIL-DETAIL only for a status that is not completed).
assert_in  "prompt no repo: missing proofs named" "missing proofs"
assert_in  "prompt no repo: detail dumped before delete" "FAIL-DETAIL dev-container-run:"
kill "$fake_pid" 2>/dev/null

# An answer without the os-release lines means the run happened outside
# the dev container image.
run_case "line 8: a missing dev-container proof fails the check" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_PROMPT_TRANSCRIPT=no-os-release \
  ALCOVE_SUITE_MODEL_CREDENTIAL=alcove-suite-model-test \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l8c"
assert_in  "prompt no os-release: reported" "REPORT: FAIL dev-container-run"
assert_not_in "prompt no os-release: no report-only tag" "REPORT: FAIL dev-container-run (report only)"
kill "$fake_pid" 2>/dev/null

# An answer with no marker lines at all fails even though the session's
# prompt carries every marker (the fake serves the real prompt in the
# session detail, like the real Bridge): the check reads the transcript
# endpoint, never the prompt-bearing detail body.
run_case "line 8: markers only in the prompt fail the check" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_PROMPT_TRANSCRIPT=no-marker \
  ALCOVE_SUITE_MODEL_CREDENTIAL=alcove-suite-model-test \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l8e"
assert_in  "prompt no marker: reported" "REPORT: FAIL dev-container-run"
assert_not_in "prompt no marker: no report-only tag" "REPORT: FAIL dev-container-run (report only)"
kill "$fake_pid" 2>/dev/null

# A run recorded as an error fails the check, deciding.
run_case "line 8: an error status fails the check" 1 \
  "${SCHED_ENV[@]}" \
  FAKE_SCHEDULE_MODE=once FAKE_PROMPT_RECORDS=error \
  ALCOVE_SUITE_MODEL_CREDENTIAL=alcove-suite-model-test \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l8d"
assert_in  "prompt error: reported" "REPORT: FAIL dev-container-run"
assert_not_in "prompt error: no report-only tag" "REPORT: FAIL dev-container-run (report only)"
kill "$fake_pid" 2>/dev/null

# --- lines 6 and 7: GitLab publish and the workflow with a bridge action ----
#
# Both checks need the throwaway GitLab test project, so each case starts
# a fake GitLab (fake_gitlab.py) next to the fake Bridge and hands both
# of them the same URL, token and project the suite gets: the fake
# Bridge's fixture run and workflow simulation publish through the same
# API the real ones use, so the suite's read-back and cleanup logic runs
# end to end. Both checks SKIP without the settings, which the pass route
# above already asserts. Both stay report only on staging for good: the
# production canary proves them (the goal's criterion 8), so their
# failures below exit 0 with the report-only tag.

# run_gl_case NAME EXPECTED_EXIT [extra env assignments...] — run_case
# plus a fake GitLab. The GitLab's event log lands in $glevents.
run_gl_case() {
  local name="$1" want="$2"
  shift 2
  work="$(mktemp -d)"
  out="$work/out"
  events="$work/events"
  glevents="$work/glevents"
  : > "$events"
  : > "$glevents"
  port_file="$work/port"
  gl_port_file="$work/glport"
  env FAKE_STATE_FILE="$glevents" FAKE_PORT=0 "$@" \
    python3 "$here/fake_gitlab.py" > "$gl_port_file" &
  fake_pids+=("$!")
  for _ in $(seq 1 50); do
    [ -s "$gl_port_file" ] && break
    sleep 0.1
  done
  glport="$(cat "$gl_port_file")"
  env FAKE_STATE_FILE="$events" FAKE_PORT=0 \
      FAKE_GITLAB_URL="http://127.0.0.1:$glport" \
      "${SCHED_ENV[@]}" "$@" \
    python3 "$here/fake_bridge.py" > "$port_file" &
  fake_pids+=("$!")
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
      ALCOVE_SUITE_GITLAB_URL="http://127.0.0.1:$glport" \
      ALCOVE_SUITE_GITLAB_TOKEN="alcove-suite-gitlab-test-token" \
      ALCOVE_SUITE_GITLAB_PROJECT="alcove-suite/throwaway" \
      ALCOVE_SUITE_GITLAB_RUN_WAIT=6 \
      "${SCHED_ENV[@]}" \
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

run_gl_case "line 6: gitlab publish pass (decide)" 0 \
  FAKE_SCHEDULE_MODE=once \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l6a"
assert_in  "line 6: pass reported" "REPORT: PASS gitlab-publish"
assert_in  "line 6: wording" "read back, branch deleted"
assert_in  "line 6: fixture dispatched" '"event": "agent-run", "agent": "alcove-suite-gitlab-fixture"' "$events"
assert_in  "line 6: commit landed" '"event": "commit"' "$glevents"
assert_in  "line 6: branch deleted" '"event": "branch-delete"' "$glevents"
assert_in  "line 6: run deleted" '"event": "delete"' "$events"
assert_not_in "line 6: token never in output" "alcove-suite-gitlab-test-token"
kill "$fake_pid" 2>/dev/null

# A refused push makes the run record error 9: report only, and the
# branch cleanup is skipped (there is no branch).
run_gl_case "line 6: a refused push fails the check" 0 \
  FAKE_SCHEDULE_MODE=once FAKE_GITLAB_MODE=push-refused \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l6b"
assert_in  "line 6 refused: reported" "REPORT: FAIL gitlab-publish"
assert_in  "line 6 refused: report-only tag" "REPORT: FAIL gitlab-publish (report only)"
assert_in  "line 6 refused: wording" "returned HTTP 400"
kill "$fake_pid" 2>/dev/null

run_gl_case "line 7: workflow pass (decide)" 0 \
  FAKE_SCHEDULE_MODE=once \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l7a"
assert_in  "line 7: pass reported" "REPORT: PASS workflow-run"
assert_in  "line 7: wording" "the output reached the bridge step"
assert_in  "line 7: run started" '"event": "workflow-run"' "$events"
assert_in  "line 7: agent step published" '"event": "workflow-publish"' "$events"
assert_in  "line 7: bridge action opened the MR" '"event": "workflow-open-mr", "branch": "alcove-suite-gitlab-' "$events"
assert_in  "line 7: MR in the project" '"event": "merge-request"' "$glevents"
assert_in  "line 7: MR closed, never deleted" '"event": "merge-request-close"' "$glevents"
assert_not_in "line 7: no delete of a merge request" '"event": "merge-request-delete"' "$glevents"
assert_in  "line 7: branch deleted" '"event": "branch-delete"' "$glevents"
assert_not_in "line 7: token never in output" "alcove-suite-gitlab-test-token"
# The agent step's own session is deleted by the step's session_id, the
# engine dispatched it, so the cleanup must reach it (the bridge step
# opens no session).
psid="$(grep -o '"event": "workflow-run", "id": "[^"]*", "publish_session": "[^"]*"' "$events" | head -1 | sed 's/.*"publish_session": "//;s/"$//')"
if [ -z "$psid" ] || ! grep -q "\"event\": \"delete\", \"id\": \"$psid\"" "$events"; then
  bad "line 7: the agent step's session $psid was not deleted"
else
  ok "line 7: agent step session deleted"
fi
kill "$fake_pid" 2>/dev/null

# A leftover marker merge request from an earlier run is closed by the
# sweep; an unrelated open merge request is left alone. Seeded before
# the run, so the sweep proves it closes everything it matches.
run_gl_case "line 7: the sweep closes leftover marker merge requests" 0 \
  FAKE_SCHEDULE_MODE=once FAKE_GITLAB_SEED_LEFTOVER=1 \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l7e"
assert_in  "line 7 leftover: pass reported" "REPORT: PASS workflow-run"
assert_in  "line 7 leftover: leftover closed" '"event": "merge-request-close", "iid": 1,' "$glevents"
assert_in  "line 7 leftover: run's own MR closed" '"event": "merge-request-close", "iid": 3,' "$glevents"
assert_not_in "line 7 leftover: unrelated MR untouched" '"event": "merge-request-close", "iid": 2,' "$glevents"
assert_not_in "line 7 leftover: no delete of a merge request" '"event": "merge-request-delete"' "$glevents"
assert_not_in "line 7 leftover: token never in output" "alcove-suite-gitlab-test-token"
kill "$fake_pid" 2>/dev/null

# The bridge action failing (no MR) fails the check even though the
# workflow run itself completed.
run_gl_case "line 7: a failed bridge action fails the check" 0 \
  FAKE_SCHEDULE_MODE=once FAKE_WORKFLOW_MODE=no-mr \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l7b"
assert_in  "line 7 no-mr: reported" "REPORT: FAIL workflow-run"
assert_in  "line 7 no-mr: report-only tag" "REPORT: FAIL workflow-run (report only)"
assert_in  "line 7 no-mr: wording" "the bridge step did not succeed"
kill "$fake_pid" 2>/dev/null

# An agent step that produces no outputs means the bridge step consumed
# nothing: the check fails on the missing branch output.
run_gl_case "line 7: no outputs passed on fails the check" 0 \
  FAKE_SCHEDULE_MODE=once FAKE_WORKFLOW_MODE=no-output \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l7c"
assert_in  "line 7 no-output: reported" "REPORT: FAIL workflow-run"
assert_in  "line 7 no-output: wording" "produced no branch output"
kill "$fake_pid" 2>/dev/null

# A run that never ends is cancelled by the check, then fails.
run_gl_case "line 7: a stuck run is cancelled and fails" 0 \
  FAKE_SCHEDULE_MODE=once FAKE_WORKFLOW_HANG=1 \
  ALCOVE_SUITE_DEPLOYED_AT="$dep_now" \
  ALCOVE_SUITE_STATE_FILE="$sdir/state-l7d"
assert_in  "line 7 stuck: reported" "REPORT: FAIL workflow-run"
assert_in  "line 7 stuck: wording" "ended as 'stuck'"
assert_in  "line 7 stuck: cancelled" '"event": "workflow-cancel"' "$events"
# The cancel route deletes the agent step's session too.
psid="$(grep -o '"event": "workflow-run", "id": "[^"]*", "publish_session": "[^"]*"' "$events" | head -1 | sed 's/.*"publish_session": "//;s/"$//')"
if [ -z "$psid" ] || ! grep -q "\"event\": \"delete\", \"id\": \"$psid\"" "$events"; then
  bad "line 7 stuck: the agent step's session $psid was not deleted"
else
  ok "line 7 stuck: agent step session deleted"
fi
kill "$fake_pid" 2>/dev/null

# --- the production canary (canary.sh) ---------------------------------------
#
# The canary runs the same shared GitLab bodies (lib/gitlab.sh) against
# the same fake Bridge and fake GitLab, but always decides: a failed
# check exits 1 with no report-only tag, and a missing login or missing
# settings SKIP visibly without holding anything.

# run_canary_case NAME EXPECTED_EXIT [extra env assignments...] — the
# run_gl_case shape, but invoking canary.sh.
run_canary_case() {
  local name="$1" want="$2"
  shift 2
  work="$(mktemp -d)"
  out="$work/out"
  events="$work/events"
  glevents="$work/glevents"
  : > "$events"
  : > "$glevents"
  port_file="$work/port"
  gl_port_file="$work/glport"
  env FAKE_STATE_FILE="$glevents" FAKE_PORT=0 "$@" \
    python3 "$here/fake_gitlab.py" > "$gl_port_file" &
  fake_pids+=("$!")
  for _ in $(seq 1 50); do
    [ -s "$gl_port_file" ] && break
    sleep 0.1
  done
  glport="$(cat "$gl_port_file")"
  env FAKE_STATE_FILE="$events" FAKE_PORT=0 \
      FAKE_GITLAB_URL="http://127.0.0.1:$glport" \
      FAKE_SCHEDULE_MODE=once "$@" \
    python3 "$here/fake_bridge.py" > "$port_file" &
  fake_pids+=("$!")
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
      ALCOVE_SUITE_POLL_INTERVAL=0.2 \
      ALCOVE_SUITE_GITLAB_URL="http://127.0.0.1:$glport" \
      ALCOVE_SUITE_GITLAB_TOKEN="alcove-suite-gitlab-test-token" \
      ALCOVE_SUITE_GITLAB_PROJECT="alcove-suite/throwaway" \
      ALCOVE_SUITE_GITLAB_RUN_WAIT=6 \
      ALCOVE_SUITE_FIXTURE_REPO_URL="https://example.invalid/fixture-repo" \
      "$@" \
      bash "$here/canary.sh" > "$out" 2>&1
  got=$?
  if [ "$got" != "$want" ]; then
    bad "$name: canary.sh exited $got, want $want"
    sed 's/^/    /' "$out"
  else
    ok "$name (exit $got)"
  fi
}

run_canary_case "canary: pass (decide)" 0
assert_in  "canary: gitlab-publish passed" "REPORT: PASS gitlab-publish"
assert_in  "canary: workflow-run passed" "REPORT: PASS workflow-run"
assert_in  "canary: sign-in passed" "REPORT: PASS canary-sign-in"
assert_in  "canary: summary" "REPORT: canary checks: 3 passed, 0 failed, 0 skipped"
assert_not_in "canary: no report-only tag anywhere" "(report only)"
assert_not_in "canary: token never in output" "alcove-suite-gitlab-test-token"
kill "$fake_pid" 2>/dev/null

# A refused push fails the check, and because the canary has no
# report-only list the failure decides: exit 1, no tag.
run_canary_case "canary: a failed check decides" 1 FAKE_GITLAB_MODE=push-refused
assert_in  "canary refused: reported" "REPORT: FAIL gitlab-publish"
assert_not_in "canary refused: no report-only tag" "REPORT: FAIL gitlab-publish (report only)"
assert_in  "canary refused: summary counts the failure" "1 failed"
assert_in  "canary refused: run deleted anyway" '"event": "delete"' "$events"
kill "$fake_pid" 2>/dev/null

# The leftover sweep: a marker branch and a marker merge request from an
# earlier cut-off run are cleaned up before the checks; an unrelated
# merge request is left alone.
run_canary_case "canary: the sweep cleans earlier runs' leftovers" 0 \
  FAKE_GITLAB_SEED_LEFTOVER=1 FAKE_GITLAB_SEED_BRANCH=1
assert_in  "canary sweep: leftover branch deleted" '"event": "branch-delete", "branch": "alcove-suite-gitlab-leftover"' "$glevents"
assert_in  "canary sweep: leftover MR closed" '"event": "merge-request-close", "iid": 1,' "$glevents"
assert_not_in "canary sweep: unrelated MR untouched" '"event": "merge-request-close", "iid": 2,' "$glevents"
assert_not_in "canary sweep: no delete of a merge request" '"event": "merge-request-delete"' "$glevents"
kill "$fake_pid" 2>/dev/null

# A sweep failure must decide the exit even when every check after it
# passes: the leftover branch delete is refused, both checks go green,
# and the run still ends 1 with the sweep failure counted (review
# 2026-12-30: a failed sweep could end green before).
run_canary_case "canary: a failed sweep decides the exit" 1 \
  FAKE_GITLAB_MODE=sweep-refused FAKE_GITLAB_SEED_LEFTOVER=1 FAKE_GITLAB_SEED_BRANCH=1
assert_in  "canary sweep-refused: reported" "REPORT: FAIL canary-sweep"
assert_in  "canary sweep-refused: checks still ran" "REPORT: PASS gitlab-publish"
assert_in  "canary sweep-refused: summary counts it" "REPORT: canary checks: 2 passed, 1 failed, 0 skipped"
kill "$fake_pid" 2>/dev/null

# Unreachable or non-200 listings are reported, never skipped silently.
run_canary_case "canary: a down listing is reported" 1 \
  FAKE_GITLAB_MODE=listings-down
assert_in  "canary listings-down: branch listing reported" "REPORT: FAIL canary-sweep: branch listing returned 500"
assert_in  "canary listings-down: MR listing reported" "REPORT: FAIL canary-sweep: merge request listing returned 500"
kill "$fake_pid" 2>/dev/null

# canary_required (the promoter setting) turns every SKIP into a failure:
# a missing login or a missing key can never make a set-up canary look
# green.
work="$(mktemp -d)"
out="$work/out"
: > "$out"
port_file="$work/port"
env FAKE_PORT=0 python3 "$here/fake_bridge.py" > "$port_file" &
fake_pids+=("$!")
for _ in $(seq 1 50); do [ -s "$port_file" ] && break; sleep 0.1; done
port="$(cat "$port_file")"
env ALCOVE_TARGET_URL="http://127.0.0.1:$port" \
    ALCOVE_EXPECTED_VERSION="9.9.9" \
    ALCOVE_CANARY_REQUIRED=1 \
    bash "$here/canary.sh" > "$out" 2>&1 \
  && { bad "canary: required with no login exited 0"; sed 's/^/    /' "$out"; } \
  || ok "canary: required with no login exits 1"
assert_in  "canary required: no-login failure named" "REPORT: FAIL canary: no canary test login configured"
kill "$fake_pid" 2>/dev/null

run_canary_case "canary: required with no GitLab settings fails" 1 \
  ALCOVE_CANARY_REQUIRED=1 ALCOVE_SUITE_GITLAB_URL= ALCOVE_SUITE_GITLAB_TOKEN= ALCOVE_SUITE_GITLAB_PROJECT=
assert_in  "canary required no-gitlab: publish fails not skips" "REPORT: FAIL gitlab-publish: no GitLab test project configured"
assert_in  "canary required no-gitlab: workflow fails not skips" "REPORT: FAIL workflow-run: no GitLab test project configured"
assert_not_in "canary required no-gitlab: no SKIP line" "REPORT: SKIP"
assert_not_in "canary required no-gitlab: summary has no skips" ", 1 skipped" "$out"
kill "$fake_pid" 2>/dev/null

# Without the canary login the run SKIPs visibly and holds nothing.
work="$(mktemp -d)"
out="$work/out"
events="$work/events"
: > "$events"
port_file="$work/port"
env FAKE_STATE_FILE="$events" FAKE_PORT=0 \
  python3 "$here/fake_bridge.py" > "$port_file" &
fake_pids+=("$!")
for _ in $(seq 1 50); do
  [ -s "$port_file" ] && break
  sleep 0.1
done
port="$(cat "$port_file")"
env ALCOVE_TARGET_URL="http://127.0.0.1:$port" \
    ALCOVE_EXPECTED_VERSION="9.9.9" \
    bash "$here/canary.sh" > "$out" 2>&1 \
  && ok "canary: no login exits 0" \
  || { bad "canary: no login exited non-zero"; sed 's/^/    /' "$out"; }
assert_in  "canary: no login skips visibly" "REPORT: SKIP canary: no canary test login configured"
assert_in  "canary: no login summary" "REPORT: canary checks: 0 passed, 0 failed, 1 skipped"
assert_in  "canary: health still ran" "PASS: healthy on 9.9.9"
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
