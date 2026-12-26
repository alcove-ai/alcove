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
# prints goes through mask() (the plain password, its JSON-escaped form and
# the twice-escaped form a body-echoing server produces), and the request
# body and auth header reach curl through
# files, never the argument list. The suite runner wraps a failed run's
# whole output into its error text, from there into the pod log and the
# state file, so masking here is the last line of defense.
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
# The password is sent JSON-escaped (json_escape below), so its plain and
# escaped forms can both end up in anything we capture, and a server that
# echoes the raw request body re-encodes the escaped form a second time.
# mask() replaces all three. Bash literal replacement, not a regex: the
# password may contain any character.
escaped_pass=""
escaped_pass2=""
json_escape() {
  # Go's encoding/json escape set, which is what the Bridge's writeJSON
  # produces: backslash and quote, \n \r \t \b \f, other control characters
  # as \u00XX, and — with the encoder's default HTML escaping — the angle
  # bracket and ampersand characters as the escaped forms Go writes for them.
  local s="$1" i c d out=""
  s="${s//\\/\\\\}"
  s="${s//\"/\\\"}"
  s="${s//$'\n'/\\n}"
  s="${s//$'\r'/\\r}"
  s="${s//$'\t'/\\t}"
  s="${s//$'\b'/\\b}"
  s="${s//$'\f'/\\f}"
  s="${s//</\\u003c}"
  s="${s//>/\\u003e}"
  s="${s//&/\\u0026}"
  for ((i = 0; i < ${#s}; i++)); do
    c="${s:i:1}"
    if printf -v d '%d' "'$c" 2>/dev/null && (( d < 32 )); then
      printf -v c '\\u%04x' "$d"
    fi
    out+="$c"
  done
  printf '%s' "$out"
}
escaped_pass="$(json_escape "$pass")"
escaped_pass2="$(json_escape "$escaped_pass")"
mask() {
  local s="$1"
  # Longest form first: replacing the plain form before the escaped ones
  # would chew an escaped password into pieces and leave redaction gaps.
  if [ -n "$escaped_pass2" ] && [ "$escaped_pass2" != "$escaped_pass" ] &&
     [ "$escaped_pass2" != "$pass" ]; then
    s="${s//"$escaped_pass2"/**REDACTED**}"
  fi
  if [ -n "$escaped_pass" ] && [ "$escaped_pass" != "$pass" ]; then
    s="${s//"$escaped_pass"/**REDACTED**}"
  fi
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
datafile="$(mktemp)"
authfile="$(mktemp)"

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

# request METHOD PATH [DATA [TIMEOUT]] -> sets code, body. Authenticated
# once logged in. The body and the auth header travel through files, not
# curl's argument list: they hold the password and the token, and the
# process list is world-readable.
request() {
  local method="$1" path="$2" data="${3:-}" tmo="${4:-$req_timeout}" auth_args=()
  if [ -n "$token" ]; then
    printf 'Authorization: Bearer %s' "$token" > "$authfile"
    auth_args=(-H @"$authfile")
  fi
  if [ -n "$data" ]; then
    printf '%s' "$data" > "$datafile"
    code="$(curl -sS --max-time "$tmo" -o "$bodyfile" -w '%{http_code}' \
      -X "$method" "${auth_args[@]}" -H 'Content-Type: application/json' \
      --data @"$datafile" "$base$path")" || return 1
  else
    code="$(curl -sS --max-time "$tmo" -o "$bodyfile" -w '%{http_code}' \
      -X "$method" "${auth_args[@]}" "$base$path")" || return 1
  fi
  body="$(cat "$bodyfile")"
  return 0
}

# cleanup_sessions cancels and deletes only this suite's own leftover
# sessions — submitter is the test user AND prompt carries the suite's
# marker prefix — except the one named in $1 (keep, may be empty). The test
# user's team may hold real sessions that are not ours: anything that does
# not match both conditions is left alone. It runs on failure as well: a
# failed run must leave staging as it found it.
cleanup_sessions() {
  local keep="${1:-}" i id sstatus failed=0
  request GET "/api/v1/sessions?per_page=100" || return 1
  [ "$code" = "200" ] || return 1
  # Every session object carries id, submitter and prompt (Go's encoder
  # keeps them in that order, omitempty on none of the three), so the three
  # lists line up index by index. If they ever do not, delete nothing: a
  # mismatched list means the shape changed and this parser cannot be
  # trusted to pick the right sessions.
  mapfile -t ids < <(printf '%s' "$body" | grep -o '"id":"[0-9a-f-]\{36\}"' | cut -d'"' -f4)
  mapfile -t subs < <(printf '%s' "$body" | grep -o '"submitter":"[^"]*"' | cut -d'"' -f4)
  mapfile -t prompts < <(printf '%s' "$body" | grep -o '"prompt":"[^"]*"' | cut -d'"' -f4)
  if [ "${#ids[@]}" -ne "${#subs[@]}" ] || [ "${#ids[@]}" -ne "${#prompts[@]}" ]; then
    echo "REPORT: FAIL cleanup: session list shape unexpected (ids ${#ids[@]}, submitters ${#subs[@]}, prompts ${#prompts[@]}); nothing deleted" >&2
    return 1
  fi
  for i in "${!ids[@]}"; do
    id="${ids[$i]}"
    [ "$id" != "$keep" ] || continue
    [ "${subs[$i]}" = "$user" ] || continue
    case "${prompts[$i]}" in
      *ALCOVE-SUITE-MARKER-*) ;;
      *) continue ;;
    esac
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
      report PASS cleanup "the suite's own sessions removed"
    else
      report FAIL cleanup "cleanup did not complete (see log above)"
      if [ "$mode" = decide ]; then rc=1; fi
    fi
    # The Bridge has no token-revocation endpoint; the token expires on its
    # own (8 hours). Sign out = discard it here, and it is masked out of all
    # output by mask() anyway.
    token=""
  fi
  rm -f "$bodyfile" "$datafile" "$authfile"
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

# 1. Sign in (with its own deadline: a wedged login must not eat the
# request budget of the steps after it).
request POST /api/v1/auth/login \
  "$(printf '{"username":"%s","password":"%s"}' "$(json_escape "$user")" "$(json_escape "$pass")")" \
  "$login_timeout"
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
# keeps the suite the only thing on the install with its marker in a prompt.
if cleanup_sessions ""; then
  report PASS leftovers "cleared before the run"
else
  report FAIL leftovers "could not clear earlier sessions"
  note_work_result 1 leftovers
  work_exit
fi

# 3. Start a small task: /bin/sh prints a random marker and the container's
# hostname (the task image has no hostname binary; task-command.sh reads
# /etc/hostname, which the runtime fills with the task pod's name). No
# repository, no model — the only moving part is the dispatch path itself.
marker="ALCOVE-SUITE-MARKER-$(tr -dc 'a-f0-9' </dev/urandom | head -c 16)"
cmd="$(bash "$(dirname "$0")/task-command.sh" "$marker")"
# The prompt carries the marker: it is what tells this suite's sessions
# apart from everything else on the install (see cleanup_sessions).
request POST /api/v1/sessions \
  "$(printf '{"prompt":"%s","executable":{"url":"/bin/sh","args":["-c","%s"]},"timeout":%s}' "$marker" "$(json_escape "$cmd")" "$task_timeout")"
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
#
# DRILL (issue 772 pull request, bench thread): the required prefix below
# carries a drill- prefix the real cluster never produces, so this check
# fails against real staging while CI's self-test (whose fake Bridge serves
# drill- hostnames) stays green. It exists to make one release fail the
# staging work checks on purpose, proving the decide-mode gate. Reverted in
# the next pull request.
hostline="$(printf '%s' "$body" | grep -o "$marker host=[^\"\\\\]*" | head -1)"
host="${hostline##*host=}"
if printf '%s' "$body" | grep -q "$marker"; then
  if [ -n "$host" ] && [ "${host#drill-alcove-task-$task_id}" != "$host" ]; then
    report PASS completion "marker present, exit code 0, ran as pod $host"
  else
    report FAIL completion "marker present but no pod hostname proof: got '${host:-none}' want prefix drill-alcove-task-$task_id"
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
