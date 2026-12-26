#!/usr/bin/env bash
# The staging suite. Two layers:
#
#   Deciding checks (always run, always decide): staging is healthy, and it
#   runs exactly the promoted version.
#
#   Work checks (sign in as a dedicated test user, run a small task on the
#   cluster, see it finish with a random marker, clean up): they prove the
#   dispatch path end to end — auth backend, session creation, the runtime
#   scheduling a container, results landing in the database.
#
# Safe start: while ALCOVE_SUITE_MODE is "report" (the default) the work
# checks run beside the decision — every result is printed as a REPORT: line
# (which the promoter writes to its log and the staging status text) but only
# the health checks decide pass or fail. A later release flips the mode to
# "decide" and the same checks become the decision. If the two login
# variables are unset the work checks are SKIPped (not failed): releases must
# keep flowing in the window before the suite's credentials land.
#
# Contract:
#   ALCOVE_TARGET_URL            install base URL (no trailing slash)
#   ALCOVE_EXPECTED_VERSION      version without the v (e.g. 0.63.6)
#   ALCOVE_STAGING_TEST_USERNAME test user for the work checks (optional)
#   ALCOVE_STAGING_TEST_PASSWORD its password (optional)
#   ALCOVE_SUITE_MODE            report (default) or decide
# Exit 0 = pass, 1 = fail. Only bash, curl and coreutils are needed, so the
# runner image stays small.
#
# The login is masked before any output is captured: every line this script
# prints goes through mask(), and curl bodies are never echoed raw. The suite
# runner wraps a failed run's whole output into its error text, from there
# into the pod log and the state file, so masking here is the last line of
# defense.
#
# Every step has its own deadline (the *_TIMEOUT variables below), all of
# them far below the runner's own overall timeout: a hung step fails this
# script cleanly with a message and a cleanup, instead of the runner killing
# the whole suite and reporting nothing useful.

set -uo pipefail

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

[ -n "${ALCOVE_TARGET_URL:-}" ] || fail "ALCOVE_TARGET_URL not set"
[ -n "${ALCOVE_EXPECTED_VERSION:-}" ] || fail "ALCOVE_EXPECTED_VERSION not set"

base="${ALCOVE_TARGET_URL%/}"
mode="${ALCOVE_SUITE_MODE:-report}"
case "$mode" in
  report|decide) ;;
  *) fail "ALCOVE_SUITE_MODE must be report or decide, got: $mode" ;;
esac

user="${ALCOVE_STAGING_TEST_USERNAME:-}"
pass="${ALCOVE_STAGING_TEST_PASSWORD:-}"

# Per-step deadlines, in seconds. Overridable so the tests can shrink them.
login_timeout="${ALCOVE_SUITE_LOGIN_TIMEOUT:-30}"
req_timeout="${ALCOVE_SUITE_REQUEST_TIMEOUT:-30}"
task_timeout="${ALCOVE_SUITE_TASK_TIMEOUT:-120}"     # passed to the task itself
wait_timeout="${ALCOVE_SUITE_WAIT_TIMEOUT:-300}"    # our deadline to see it finish
poll_interval="${ALCOVE_SUITE_POLL_INTERVAL:-5}"

# --- masking ---------------------------------------------------------------
mask() {
  # Replace the password (and the session token, once we have one) with a
  # placeholder in anything we print. Bash literal replacement, not a regex:
  # the password may contain any character.
  local s="$1"
  if [ -n "$pass" ]; then
    s="${s//"$pass"/**REDACTED**}"
  fi
  if [ -n "${token:-}" ]; then
    s="${s//"$token"/**REDACTED**}"
  fi
  printf '%s' "$s"
}

report() { # state check detail
  local state="$1" check="$2" detail="$3"
  echo "REPORT: $state $check: $(mask "$detail")"
}

work_failures=0
work_skips=0
note_work_result() { # exit-code-of-check check-name
  if [ "$1" != 0 ]; then
    work_failures=$(( work_failures + 1 ))
  fi
}

# work_exit ends the run after a failed work check: the exit code follows the
# mode (decide fails the suite, report leaves the decision to health alone),
# and the finish trap still cleans up whatever the failed run left behind.
work_exit() {
  if [ "$mode" = decide ]; then
    exit 1
  fi
  exit 0
}

# --- deciding checks: health + exact version -------------------------------

url="$base/api/v1/health"
bodyfile="$(mktemp)"

code="$(curl -sS --max-time 30 -o "$bodyfile" -w '%{http_code}' "$url")" \
  || fail "health endpoint unreachable: $url"

body="$(cat "$bodyfile")"
[ "$code" = "200" ] || fail "health status $code, want 200: $body"
echo "$body" | grep -q '"status":"healthy"' || fail "install not healthy: $body"
echo "$body" | grep -q '"db":true' || fail "database not up: $body"
echo "$body" | grep -q "\"version\":\"$ALCOVE_EXPECTED_VERSION\"" \
  || fail "wrong version: $body (want $ALCOVE_EXPECTED_VERSION)"

echo "PASS: healthy on $ALCOVE_EXPECTED_VERSION"

# --- work checks ------------------------------------------------------------

token=""
current_session=""
task_id=""

# json_escape makes a value safe to embed inside a JSON string literal.
json_escape() {
  local s="$1"
  s="${s//\\/\\\\}"
  s="${s//\"/\\\"}"
  printf '%s' "$s"
}

# request METHOD PATH [DATA] -> sets code, body. Authenticated once logged in.
request() {
  local method="$1" path="$2" data="${3:-}" auth_args=()
  if [ -n "$token" ]; then
    auth_args=(-H "Authorization: Bearer $token")
  fi
  if [ -n "$data" ]; then
    code="$(curl -sS --max-time "$req_timeout" -o "$bodyfile" -w '%{http_code}' \
      -X "$method" "${auth_args[@]}" -H 'Content-Type: application/json' \
      --data "$data" "$base$path")" || return 1
  else
    code="$(curl -sS --max-time "$req_timeout" -o "$bodyfile" -w '%{http_code}' \
      -X "$method" "${auth_args[@]}" "$base$path")" || return 1
  fi
  body="$(cat "$bodyfile")"
  return 0
}

# cleanup_sessions cancels and deletes every session the test user can see,
# except the one named in $1 (keep, may be empty). The test user exists only
# for this suite and its personal team holds only this suite's sessions, so
# everything else is a leftover of an earlier run that was cut off. It runs
# on failure as well: a failed run must leave staging as it found it.
cleanup_sessions() {
  local keep="${1:-}" id sstatus failed=0
  request GET "/api/v1/sessions?per_page=100" || return 1
  [ "$code" = "200" ] || return 1
  for id in $(printf '%s' "$body" | grep -o '"id":"[0-9a-f-]\{36\}"' | cut -d'"' -f4); do
    [ "$id" != "$keep" ] || continue
    # A running session must be cancelled before it can be deleted.
    request GET "/api/v1/sessions/$id" || continue
    sstatus="$(printf '%s' "$body" | grep -o '"status":"[a-z]*"' | head -1 | cut -d'"' -f4)"
    if [ "$sstatus" = "running" ]; then
      request DELETE "/api/v1/sessions/$id" || true
    fi
    request DELETE "/api/v1/sessions/$id?action=delete" || true
    [ "$code" = "200" ] || failed=1
  done
  return "$failed"
}

# The final cleanup always runs, pass or fail, after any step.
finish() {
  local rc=$?
  if [ -n "$token" ]; then
    if cleanup_sessions ""; then
      report PASS cleanup "all sessions of the test user removed"
    else
      report FAIL cleanup "cleanup did not complete (see log above)"
      if [ "$mode" = decide ]; then rc=1; fi
    fi
    # The Bridge has no token-revocation endpoint; the token expires on its
    # own (8 hours). Sign out = discard it here, and it is masked out of all
    # output by mask() anyway.
    token=""
  fi
  echo "REPORT: staging-work checks: $(( ${work_total:-0} - work_failures - work_skips )) passed, $work_failures failed, $work_skips skipped"
  exit "$rc"
}
trap finish EXIT

if [ -z "$user" ] || [ -z "$pass" ]; then
  report SKIP work-checks "no test login configured (ALCOVE_STAGING_TEST_USERNAME/PASSWORD unset); only health and version ran"
  work_skips=1
  work_total=1
  if [ "$mode" = decide ]; then
    fail "decide mode requires the test login"
  fi
  exit 0
fi

work_total=6

# 1. Sign in.
request POST /api/v1/auth/login \
  "$(printf '{"username":"%s","password":"%s"}' "$(json_escape "$user")" "$(json_escape "$pass")")"
if [ "$code" != "200" ]; then
  report FAIL sign-in "login returned $code: $body"
  note_work_result 1 sign-in
  work_exit
else
  token="$(printf '%s' "$body" | grep -o '"token":"[^"]*"' | head -1 | cut -d'"' -f4)"
  if [ -z "$token" ]; then
    report FAIL sign-in "login response carried no token: $body"
    note_work_result 1 sign-in
    work_exit
  else
    report PASS sign-in "login as $user accepted"
  fi
fi

# 2. Leftovers of an earlier cut-off run: the cleanup in finish() also covers
# this, but cleaning before we start proves the install takes a delete and
# keeps the run's own session the only one in the list.
if cleanup_sessions ""; then
  report PASS leftovers "cleared before the run"
else
  report FAIL leftovers "could not clear earlier sessions"
  note_work_result 1 leftovers
  work_exit
fi

# 3. Start a small task: /bin/sh prints a random marker and the container's
# hostname. No prompt, no repository, no model — the only moving part is the
# dispatch path itself.
marker="ALCOVE-SUITE-MARKER-$(tr -dc 'a-f0-9' </dev/urandom | head -c 16)"
cmd="printf '%s host=%s\\n' '$marker' \"\$(hostname)\""
request POST /api/v1/sessions \
  "$(printf '{"executable":{"url":"/bin/sh","args":["-c","%s"]},"timeout":%s}' "$(json_escape "$cmd")" "$task_timeout")"
if [ "$code" != "201" ]; then
  report FAIL dispatch "session create returned $code: $body"
  note_work_result 1 dispatch
  work_exit
fi
current_session="$(printf '%s' "$body" | grep -o '"id":"[0-9a-f-]\{36\}"' | head -1 | cut -d'"' -f4)"
task_id="$(printf '%s' "$body" | grep -o '"task_id":"[0-9a-f-]\{36\}"' | head -1 | cut -d'"' -f4)"
if [ -z "$current_session" ] || [ -z "$task_id" ]; then
  report FAIL dispatch "session response carried no id/task_id: $body"
  note_work_result 1 dispatch
  work_exit
fi
report PASS dispatch "session $current_session accepted (task $task_id)"

# 4. See it finish, with exactly the marker.
deadline=$(( SECONDS + wait_timeout ))
outcome=""
while :; do
  request GET "/api/v1/sessions/$current_session" || true
  sstatus="$(printf '%s' "$body" | grep -o '"status":"[a-z]*"' | head -1 | cut -d'"' -f4)"
  case "$sstatus" in
    completed)
      if printf '%s' "$body" | grep -q '"exit_code":0'; then
        outcome=completed
        break
      fi
      outcome="exit-code: $(printf '%s' "$body" | grep -o '"exit_code":[-0-9]*' | head -1)"
      break
      ;;
    error|timeout|cancelled)
      outcome="task ended as $sstatus"
      break
      ;;
  esac
  if [ "$SECONDS" -ge "$deadline" ]; then
    outcome="timeout after ${wait_timeout}s (last status: ${sstatus:-unknown})"
    break
  fi
  sleep "$poll_interval"
done
if [ "$outcome" != completed ]; then
  report FAIL completion "task did not finish cleanly: $outcome"
  note_work_result 1 completion
  work_exit
fi

# The marker, and the proof it ran as a container on the cluster: the pod's
# hostname is the Job pod name the cluster gave this task,
# alcove-task-<task_id>-<suffix>, and it is different every run. A response
# forged or cached anywhere else in the chain cannot know it.
hostline="$(printf '%s' "$body" | grep -o "$marker host=[^\"\\\\]*" | head -1)"
host="${hostline##*host=}"
if printf '%s' "$body" | grep -q "$marker"; then
  if [ -n "$host" ] && [ "${host#alcove-task-$task_id}" != "$host" ]; then
    report PASS completion "marker present, exit code 0, ran as pod $host"
  else
    report FAIL completion "marker present but no pod hostname proof: got '${host:-none}' want prefix alcove-task-$task_id"
    note_work_result 1 completion
    work_exit
  fi
else
  report FAIL completion "task completed without the marker in its transcript"
  note_work_result 1 completion
  work_exit
fi

# 5. Delete the session (finish() would too; doing it here proves the delete
# path on the pass route as its own check).
request DELETE "/api/v1/sessions/$current_session?action=delete"
if [ "$code" = "200" ]; then
  report PASS delete "session deleted"
  current_session=""
else
  report FAIL delete "delete returned $code: $body"
  note_work_result 1 delete
  work_exit
fi

# 6. Sign out (the token is discarded in finish(); nothing else to revoke).
report PASS sign-out "token discarded (the Bridge has no revocation endpoint; it expires on its own)"

[ "$work_failures" = 0 ] || [ "$mode" = report ] || exit 1
exit 0
