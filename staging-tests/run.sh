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
# Report-only checks: a new work check starts on the report_only list
# below. A listed check runs on every release against the real staging
# and reports PASS or FAIL like the others, but its failure never changes
# the exit code and never stops the checks after it: a check proven
# nowhere yet must not block a production release on a false red. Its
# FAIL lines say "(report only)" so nobody reads one as a blocked
# release. When a listed check has passed against the real staging, a
# one-line change takes it off the list and its failures decide from
# then on. Everything not on the list decides as described above. The
# counting lives in one place, check_failed, and every failure line,
# helper or check, prints through report(), so the tag follows the list
# and no code path can look report-only while deciding, or the reverse.
#
# Contract:
#   ALCOVE_TARGET_URL            install base URL (no trailing slash)
#   ALCOVE_EXPECTED_VERSION      version without the v (e.g. 0.63.6)
#   ALCOVE_STAGING_TEST_USERNAME test user for the work checks (optional)
#   ALCOVE_STAGING_TEST_PASSWORD its password (optional)
#   ALCOVE_SUITE_MODE            report (default) or decide
#   ALCOVE_SUITE_K8S_SECRET_REF  "<secret>/<key>" of a test key in a Secret
#                                mounted into the Bridge pod, for the
#                                k8s-secret credential check (optional;
#                                the check SKIPs without it)
#   ALCOVE_SUITE_K8S_CREDENTIAL_VALUE  the dummy value that key must carry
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

# Schedule-check settings. The fixture agent (staging-tests/fixtures/) fires
# on a short cron from a fixture agent repository; with the fixture settings
# unset the schedule checks are SKIPped so releases keep flowing in the
# window before the promoter learns to pass them.
fixture_repo_url="${ALCOVE_SUITE_FIXTURE_REPO_URL:-}"
fixture_repo_ref="${ALCOVE_SUITE_FIXTURE_REPO_REF:-staging-suite-fixture}"
fixture_slot="${ALCOVE_SUITE_FIXTURE_SLOT:-300}"     # the fixture cron's slot, seconds
fixture_timeout="${ALCOVE_SUITE_FIXTURE_TIMEOUT:-480}" # the fixture run's own timeout, seconds
schedule_sync_timeout="${ALCOVE_SUITE_SCHEDULE_SYNC_TIMEOUT:-300}"
schedule_fire_timeout="${ALCOVE_SUITE_SCHEDULE_FIRE_TIMEOUT:-480}"
# Dispatch may land this late in a slot: the Bridge's scheduler ticks every
# 60 s from whenever the Bridge started (a restart moves the phase), so a due
# slot fires up to a tick late, and a replacement adds its own start-up gap.
# One tick plus a restart, about 150 s.
schedule_slack="${ALCOVE_SUITE_SCHEDULE_SLACK:-150}"
# A run still "running" this long after its slot started is stuck, not
# slow: a healthy run is dispatched within the slack and bounded by the
# fixture's own timeout, so slack plus timeout is the longest a healthy
# run can outlive its slot start. "Missed" never depends on this: an
# empty slot is a miss as soon as its count is final (start plus slack).
schedule_stuck_after="${ALCOVE_SUITE_STUCK_AFTER:-$(( fixture_timeout + schedule_slack ))}"
# The survival walk judges only a bounded window that surely contains the
# deploy: the newest count-final slot back to one hour ago (or the last
# verified slot, when that is more recent). Slots older than the window are
# never judged — they are not this release's to answer for — and their runs
# are pruned in bulk. Keeps a quiet week from turning into a walk over
# thousands of slots.
judge_window="${ALCOVE_SUITE_JUDGE_WINDOW:-3600}"
# The epoch this version was deployed, supplied by the runner. The survival
# check needs it: the release-crossing check judges the run in flight at that
# instant, and the walk judges only slots from the one before it — a fix
# released within the judged window must not answer for the slot it fixes.
# Required: without it the survival check is SKIPped, so the runner change
# that turns the checks on must pass it too.
deployed_at="${ALCOVE_SUITE_DEPLOYED_AT:-}"
state_file="${ALCOVE_SUITE_STATE_FILE:-}"
# Fixed markers shared with the fixture agent definition. Never change one
# without changing the other.
fixture_agent="alcove-suite-schedule-fixture"    # the fixture agent's name (session task_name)
fixture_entry_name="alcove-suite-fixture"       # the agent-repos entry's name
fixture_marker="ALCOVE-SUITE-SCHEDULE-FIXTURE"  # the fixture executable prints this

# Line-3/9/10 settings. The fixture agents (exec, timeout, fail) come from
# the same fixture repository, so the checks are gated on the same settings
# and SKIP when they are unset. The timeout fixture carries a 180 s timeout
# (room for a slow pod start: both enforcement paths count from the
# session's start, and a start slower than the timeout would stop the run
# before the marker is printed) and sleeps 600 s, so the wait for its state
# to settle must cover the pod's start-up plus the 180 s timeout plus one
# pass of the dispatcher's 30 s reconcile loop; the fail fixture exits at
# once. The exec fixture downloads its executable from the fixture branch
# (a raw file over https: no release machinery, no credential) and echoes
# its configured args and env into the transcript; its timeout is 300 s
# and it exits at once, so the same start-plus-timeout-plus-reconcile
# wait covers it.
timeout_agent="alcove-suite-timeout-fixture"    # dispatches a run that exceeds its timeout
fail_agent="alcove-suite-fail-fixture"          # dispatches a run that exits 7
exec_agent="alcove-suite-exec-fixture"          # downloads receiver.sh and echoes args+env
timeout_marker="ALCOVE-SUITE-TIMEOUT-FIXTURE"   # the timeout fixture prints this first
fail_marker="ALCOVE-SUITE-FAIL-FIXTURE"         # the fail fixture prints this before exiting
exec_marker="ALCOVE-SUITE-EXEC-FIXTURE"         # the exec fixture prefixes its echo lines
exec_env_marker="alcove-suite-exec-env-marker"  # the env value the fixture must see
timeout_run_wait="${ALCOVE_SUITE_TIMEOUT_RUN_WAIT:-600}"
fail_run_wait="${ALCOVE_SUITE_FAIL_RUN_WAIT:-120}"
exec_run_wait="${ALCOVE_SUITE_EXEC_RUN_WAIT:-600}"
# Line-4 settings. The stored-credential check needs nothing beyond the
# fixture repository: the suite itself creates the dummy credential
# (name below, random marker value) through the Bridge's credential API
# and deletes it afterwards, so provisioning is test data the suite owns.
# The k8s-secret variant is not self-service — it needs a test key in a
# Secret mounted into the Bridge pod — so its check SKIPs until the
# runner is told the reference and the expected value:
# ALCOVE_SUITE_K8S_SECRET_REF is the "<secret-name>/<key>" the fixture
# agent's k8s-secret: credential reference names, and
# ALCOVE_SUITE_K8S_CREDENTIAL_VALUE the dummy value the key must carry. The
# third line-4 run (a model provider call) needs a working model
# credential on staging and rides the same provisioning question as the
# line-8 prompt fixture, so it is not part of this check yet.
cred_agent="alcove-suite-cred-fixture"          # the stored-credential fixture agent
cred_name="alcove-suite-cred-fixture"           # the dummy credential's fixed name
k8s_agent="alcove-suite-k8scred-fixture"        # the k8s-secret fixture agent
k8s_secret_ref="${ALCOVE_SUITE_K8S_SECRET_REF:-}"
k8s_cred_value="${ALCOVE_SUITE_K8S_CREDENTIAL_VALUE:-}"
cred_run_wait="${ALCOVE_SUITE_CRED_RUN_WAIT:-600}"
k8s_run_wait="${ALCOVE_SUITE_K8S_RUN_WAIT:-600}"

# Line-5 settings. The outbound fixture (a direct_outbound executable
# fetching a public file) comes from the same fixture repository, so it
# is gated on the same settings and SKIPs when they are unset. The
# model-call fixture is a minimal prompt agent: one model call through
# the Gate proxy in monitor mode and nothing else. It needs a model
# provider credential provisioned for the test user (goal line 4), so
# the check SKIPs while ALCOVE_SUITE_MODEL_CREDENTIAL names none; the
# name is only used in the skip line, never the credential itself.
outbound_agent="alcove-suite-outbound-fixture"  # direct_outbound executable run
model_agent="alcove-suite-model-fixture"        # one model call through the Gate
outbound_marker="ALCOVE-SUITE-OUTBOUND-FIXTURE" # the outbound fixture prints this
model_marker="ALCOVE-SUITE-MODEL-FIXTURE"       # the model fixture must print this
model_credential="${ALCOVE_SUITE_MODEL_CREDENTIAL:-}"
outbound_run_wait="${ALCOVE_SUITE_OUTBOUND_RUN_WAIT:-600}"
model_run_wait="${ALCOVE_SUITE_MODEL_RUN_WAIT:-600}"

# Line-8 settings. The prompt fixture is a prompt agent with a public
# dev container image and the fixture repo group (both already in the
# fixture repository): its answer must prove the run happened inside
# the dev container (python, which only the image provides) and that
# the group's repository was checked out (the repo's README). Like the
# model fixture it needs the model provider credential (goal line 4),
# so the check SKIPs while ALCOVE_SUITE_MODEL_CREDENTIAL names none.
prompt_agent="alcove-suite-prompt-fixture"     # prompt agent in a dev container
prompt_marker="ALCOVE-SUITE-PROMPT-FIXTURE"    # the prompt fixture prints this
prompt_repo_needle="# alcove-tests"            # head of the group repo's README
prompt_run_wait="${ALCOVE_SUITE_PROMPT_RUN_WAIT:-600}"

# Line-6/7 settings. The GitLab fixture pushes a marker commit to a
# throwaway test project and the workflow fixture's bridge action opens
# a draft merge request from the branch it produced. The project's URL,
# path and token are test data provisioned for the suite (goal: created
# as test data, deleted afterwards); all three reach the checks only
# through environment settings, never a fixture file, and the checks
# SKIP while they are unset. The token travels through files, not curl's
# argument list, and is masked out of all output like the password.
gitlab_agent="alcove-suite-gitlab-fixture"    # pushes the marker commit
gitlab_workflow="alcove-suite-workflow-fixture" # the fixture workflow's name
gitlab_marker="ALCOVE-SUITE-GITLAB-FIXTURE"   # the fixture prints/commits this
workflow_marker="ALCOVE-SUITE-WORKFLOW-FIXTURE" # the draft MR title carries this
gitlab_url="${ALCOVE_SUITE_GITLAB_URL:-}"
gitlab_token="${ALCOVE_SUITE_GITLAB_TOKEN:-}"
gitlab_project="${ALCOVE_SUITE_GITLAB_PROJECT:-}"
gitlab_run_wait="${ALCOVE_SUITE_GITLAB_RUN_WAIT:-600}"
gitlab_poll_interval="${ALCOVE_SUITE_GITLAB_POLL_INTERVAL:-$poll_interval}"
# Checks that report but do not decide yet (see the header). A check
# comes off this list in a one-line change once it has passed against
# the real staging. timeout-failure and transcripts came off after
# v0.63.26 proved them on the real staging (the promoter's staging run
# of that release: timeout run recorded "timeout" at 182 s end to end,
# fail run "error" with exit code 7, both transcripts read after a fresh
# sign-in). executable-run came off after v0.63.28 proved it there (the
# exec fixture ran as a pod with its args and env in the transcript).
# ALCOVE_SUITE_REPORT_ONLY overrides the list (empty empties it) so the
# tests can prove the off-the-list behaviour.
report_only="${ALCOVE_SUITE_REPORT_ONLY-k8s-cred-run model-call gitlab-publish workflow-run dev-container-run}"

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
  if [ -n "${gitlab_token:-}" ]; then
    s="${s//"$gitlab_token"/**REDACTED**}"
  fi
  printf '%s' "$s"
}

report() { # state check detail
  local state="$1" check="$2" detail="$3"
  local tag=""
  if [ "$state" = FAIL ] && is_report_only "$check"; then
    tag=" (report only)"
  fi
  echo "REPORT: $state $check$tag: $(mask "$detail")"
}

is_report_only() { # check-name -> 0 when it is on the list
  case " $report_only " in
    *" $1 "*) return 0 ;;
  esac
  return 1
}

work_failures=0
work_skips=0
report_only_failures=0
note_work_result() { # exit-code-of-check check-name
  if [ "$1" != 0 ]; then
    work_failures=$(( work_failures + 1 ))
  fi
}

# report_only_fail COUNT -> records that COUNT report-only check(s)
# failed. The failure is reported above with its "(report only)" tag,
# never changes the exit code, and never stops the checks after it; the
# summary line carries it so a red report-only check is still visible.
report_only_fail() {
  report_only_failures=$(( report_only_failures + "$1" ))
}

# check_failed CHECK -> the one place a failed check is counted. On the
# report-only list the failure reports only: counted above, decides
# nothing, and the run continues. Off the list it is a work failure and
# ends the run in decide mode, exactly like the checks that always
# decided. Taking a check off the list needs no other change: the FAIL
# lines lost their tag the moment the list changed, and this turns the
# same failure into the deciding kind.
check_failed() {
  if is_report_only "$1"; then
    report_only_fail 1
    return 0
  fi
  work_failures=$(( work_failures + 1 ))
  work_exit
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
gitlabauthfile="$(mktemp)"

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
# The line-9 fixture runs, kept by id: their prompts carry no suite
# marker (the dispatcher records the definition's prompt), so
# cleanup_sessions cannot match them and finish() deletes them itself.
owned_agent_ids=""
timeout_session=""
fail_session=""
# The line-4 dummy credential, kept by id: created by the check, deleted
# by the check on its pass route and by finish() on a failed run, so a
# red pass leaves no credential behind.
owned_cred_id=""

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
# failed run must leave staging as it found it. The list is followed across
# every page: the API caps per_page at 100 and the team's history can be
# longer than one page.
cleanup_sessions() {
  local keep="${1:-}" i id sstatus failed=0 page pages
  local -a ids=() subs=() prompts=()
  local -a pg_ids pg_subs pg_prompts
  page=1; pages=1
  while [ "$page" -le "$pages" ]; do
    request GET "/api/v1/sessions?per_page=100&page=$page" || return 1
    [ "$code" = "200" ] || return 1
    pages="$(printf '%s' "$body" | grep -o '"pages":[0-9]*' | head -1 | cut -d: -f2-)"
    [ -n "$pages" ] || pages=1
    # Every session object carries id, submitter and prompt (Go's encoder
    # keeps them in that order, omitempty on none of the three), so the three
    # lists line up index by index. If they ever do not, delete nothing: a
    # mismatched list means the shape changed and this parser cannot be
    # trusted to pick the right sessions.
    mapfile -t pg_ids < <(printf '%s' "$body" | grep -o '"id":"[0-9a-f-]\{36\}"' | cut -d'"' -f4)
    mapfile -t pg_subs < <(printf '%s' "$body" | grep -o '"submitter":"[^"]*"' | cut -d'"' -f4)
    mapfile -t pg_prompts < <(printf '%s' "$body" | grep -o '"prompt":"[^"]*"' | cut -d'"' -f4)
    if [ "${#pg_ids[@]}" -ne "${#pg_subs[@]}" ] || [ "${#pg_ids[@]}" -ne "${#pg_prompts[@]}" ]; then
      echo "REPORT: FAIL cleanup: session list shape unexpected on page $page (ids ${#pg_ids[@]}, submitters ${#pg_subs[@]}, prompts ${#pg_prompts[@]}); nothing deleted" >&2
      return 1
    fi
    ids+=("${pg_ids[@]}") subs+=("${pg_subs[@]}") prompts+=("${pg_prompts[@]}")
    page=$(( page + 1 ))
  done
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

# --- fixture-run helpers (lines 9 and 10) -----------------------------------
#
# The timeout and fail fixtures are dispatched by name through the
# agent-definitions run endpoint (the same one the CLI uses). The
# dispatcher records the definition's prompt for these runs, which carries
# no suite marker, so cleanup_sessions (prompt-matched) never touches
# them: the checks own their sessions by id, keep them in
# owned_agent_ids, delete them at the end of check 10, and finish()
# deletes whatever a failed run left behind.

# rfc3339_epoch TS -> epoch seconds, or non-zero when TS is empty or
# unparsable. The Bridge writes RFC3339 ("...T..:..:..Z", maybe with
# fractions); strip the Z and the fractions and turn the T into a space,
# a form both GNU and busybox date accept.
rfc3339_epoch() {
  [ -n "$1" ] || return 1
  local ts="$1"
  ts="${ts%Z}"
  ts="${ts%.*}"
  ts="${ts/T/ }"
  date -u -d "$ts" +%s
}

# agent_run TAG NAME -> echoes the session id of the dispatched run, or
# returns 1 with a REPORT line (dispatch refused or no id in the reply).
# The tag names the check the failure belongs to; the report() helper
# adds the report-only tag when the check is on the list.
agent_run() {
  local tag="$1" name="$2" sid
  request POST "/api/v1/agent-definitions/$name/run" "" || return 1
  if [ "$code" != "201" ]; then
    report FAIL "$tag" "dispatching $name returned $code: $body" >&2
    return 1
  fi
  sid="$(printf '%s' "$body" | grep -o '"session_id":"[0-9a-f-]\{36\}"' | head -1 | cut -d'"' -f4)"
  if [ -z "$sid" ]; then
    report FAIL "$tag" "dispatch of $name carried no session_id: $body" >&2
    return 1
  fi
  echo "$sid"
}

# agent_wait_terminal TAG ID TIMEOUT -> polls the run until it leaves
# "running" or the deadline passes. The run's own pod enforces the
# timeout (skiff kills the executable at the task's timeout and reports
# "timeout"), so the wait must cover the pod's start-up plus the fixture
# timeout; the dispatcher's reconcile loop is only the backstop.
agent_wait_terminal() {
  local tag="$1" id="$2" tmo="$3" deadline st
  deadline=$(( SECONDS + tmo ))
  while :; do
    request GET "/api/v1/sessions/$id" || return 1
    [ "$code" = "200" ] || { report FAIL "$tag" "session $id detail returned $code: $body" >&2; return 1; }
    st="$(printf '%s' "$body" | grep -o '"status":"[a-z]*"' | head -1 | cut -d'"' -f4)"
    [ "$st" != "running" ] && return 0
    if [ "$SECONDS" -ge "$deadline" ]; then
      return 1
    fi
    sleep "$poll_interval"
  done
}

# verify_session_state TAG ID WANT_STATUS MARKER_PREFIX [WANT_EXIT] -> the
# run's recorded state is the assertion: a run that exceeds its timeout is
# "timeout", a run that exits non-zero is "error" with the exact exit
# code. The timeout run's exit code is not judged: the pod is killed at
# the timeout, so the code it reports is a kill signal's, not a state
# anyone promised. The transcript must carry the marker line with the
# pod-hostname proof, whatever the state.
verify_session_state() {
  local tag="$1" id="$2" want="$3" marker="$4" want_exit="${5:-}" st stask shostline shost
  request GET "/api/v1/sessions/$id" || return 1
  [ "$code" = "200" ] || { report FAIL "$tag" "session $id detail returned $code: $body" >&2; return 1; }
  st="$(printf '%s' "$body" | grep -o '"status":"[a-z]*"' | head -1 | cut -d'"' -f4)"
  if [ "$st" != "$want" ]; then
    report FAIL "$tag" "session $id recorded '$st', want '$want'" >&2
    return 1
  fi
  if [ -n "$want_exit" ]; then
    printf '%s' "$body" | grep -q "\"exit_code\":$want_exit" \
      || { report FAIL "$tag" "session $id exit code $(printf '%s' "$body" | grep -o '"exit_code":[-0-9]*' | head -1), want $want_exit" >&2; return 1; }
  fi
  stask="$(printf '%s' "$body" | grep -o '"task_id":"[0-9a-f-]\{36\}"' | head -1 | cut -d'"' -f4)"
  shostline="$(printf '%s' "$body" | grep -o "$marker host=[^\"\\\\]*" | head -1)"
  shost="${shostline##*host=}"
  if [ -z "$shost" ]; then
    report FAIL "$tag" "session $id transcript has no marker line ($marker host=...)" >&2
    return 1
  fi
  if [ "${shost#alcove-task-$stask}" = "$shost" ]; then
    report FAIL "$tag" "session $id ran on '$shost', want pod prefix alcove-task-$stask" >&2
    return 1
  fi
  return 0
}

# transcript_readable ID MARKER -> the static transcript endpoint answers
# 200 with the marker line in it. Read after a fresh sign-in (check 10
# discards the dispatching login first), so a transcript only the
# dispatching login could read fails here.
transcript_readable() {
  local id="$1" marker="$2"
  request GET "/api/v1/sessions/$id/transcript" || return 1
  [ "$code" = "200" ] || { report FAIL transcripts "transcript endpoint for $id returned $code: $body" >&2; return 1; }
  printf '%s' "$body" | grep -q "$marker" \
    || { report FAIL transcripts "transcript of $id carries no marker line ($marker)" >&2; return 1; }
  return 0
}

# --- schedule-check helpers -------------------------------------------------
#
# The fixture schedule's runs are dispatched by the Bridge's scheduler, not
# by the test user, so cleanup_sessions (which matches the submitter) never
# touches them: the schedule checks own their sessions, identified by the
# fixture agent's task_name through the agent= filter. The fixture agent,
# its repository and the markers live in staging-tests/fixtures/.

# fail_detail ID OWNER -> prints what a failed run recorded, masked, so the
# promoter log alone answers why a run went wrong: the session's state and
# exit code, and the tail of the run's transcript and proxy log. Called
# before finish() deletes a failed run — once it is gone, nothing answers
# these reads. Reads that fail print what happened instead of hiding it;
# every line carries the owning check so the output says whose run it was.
fail_detail() {
  local id="$1" owner="$2" detail
  request GET "/api/v1/sessions/$id" || true
  if [ "$code" = "200" ]; then
    detail="$(printf '%s' "$body" | grep -o '"status":"[a-z]*"\|"exit_code":\(-\)\{0,1\}[0-9]*\|"error":"[^"]*"' | tr '\n' ' ')"
    echo "FAIL-DETAIL $owner: session $id recorded: $(mask "$detail")"
  else
    echo "FAIL-DETAIL $owner: detail of session $id returned $code: $(mask "$body")"
  fi
  request GET "/api/v1/sessions/$id/transcript" || true
  if [ "$code" = "200" ]; then
    echo "FAIL-DETAIL $owner: transcript tail of $id: $(mask "$(printf '%s' "$body" | tail -c 1200)")"
  else
    echo "FAIL-DETAIL $owner: transcript of session $id returned $code: $(mask "$body")"
  fi
  request GET "/api/v1/sessions/$id/proxy-log" || true
  if [ "$code" = "200" ]; then
    echo "FAIL-DETAIL $owner: proxy-log tail of $id: $(mask "$(printf '%s' "$body" | tail -c 800)")"
  else
    echo "FAIL-DETAIL $owner: proxy-log of session $id returned $code: $(mask "$body")"
  fi
}

# fixture_list SINCE_EPOCH -> arrays fs_ids, fs_starts, fs_statuss: every
# fixture session started at or after SINCE_EPOCH. The agent= filter makes
# every listed session a fixture one, so the parallel id/started_at/status
# lists line up index by index (all three are always present, never
# omitted); if they ever do not, the shape changed and nothing may be
# trusted. The API caps per_page at 100 and reports "pages", and a busy
# fixture schedule can leave more than one page of history between runs, so
# every page is fetched and the arrays aggregate them all.
fixture_list() {
  local since_iso i e page pages pg_ids pg_starts_raw pg_statuss ts
  since_iso="$(date -u -d "@$1" +%Y-%m-%dT%H:%M:%SZ)" \
    || { echo "FAIL: cannot format epoch $1 as a date" >&2; return 1; }
  fs_ids=(); fs_starts=(); fs_statuss=()
  page=1; pages=1
  while [ "$page" -le "$pages" ]; do
    request GET "/api/v1/sessions?agent=$fixture_agent&since=$since_iso&per_page=100&page=$page" || return 1
    [ "$code" = "200" ] || { echo "REPORT: FAIL schedule: session list returned $code: $body" >&2; return 1; }
    pages="$(printf '%s' "$body" | grep -o '"pages":[0-9]*' | head -1 | cut -d: -f2-)"
    [ -n "$pages" ] || pages=1
    mapfile -t pg_ids < <(printf '%s' "$body" | grep -o '"id":"[0-9a-f-]\{36\}"' | cut -d'"' -f4)
    mapfile -t pg_starts_raw < <(printf '%s' "$body" | grep -o '"started_at":"[^"]*"' | cut -d'"' -f4)
    mapfile -t pg_statuss < <(printf '%s' "$body" | grep -o '"status":"[a-z]*"' | cut -d'"' -f4)
    if [ "${#pg_ids[@]}" -ne "${#pg_starts_raw[@]}" ] ||
       [ "${#pg_ids[@]}" -ne "${#pg_statuss[@]}" ]; then
      echo "REPORT: FAIL schedule: session list shape unexpected on page $page (ids ${#pg_ids[@]}, starts ${#pg_starts_raw[@]}, statuses ${#pg_statuss[@]}); nothing counted" >&2
      return 1
    fi
    for i in "${!pg_ids[@]}"; do
      # RFC3339 from the Bridge ("...T..:..:..Z", maybe with fractions), in
      # a form both GNU and busybox date accept: strip the Z and any
      # fractional seconds, turn the T into a space.
      ts="${pg_starts_raw[$i]%Z}"
      ts="${ts%.*}"
      ts="${ts/T/ }"
      e="$(date -u -d "$ts" +%s)" \
        || { echo "FAIL: cannot parse started_at ${pg_starts_raw[$i]}" >&2; return 1; }
      fs_ids+=("${pg_ids[$i]}")
      fs_starts+=("$e")
      fs_statuss+=("${pg_statuss[$i]}")
    done
    page=$(( page + 1 ))
  done
  return 0
}

# fixture_count_in_slot START END -> prints how many sessions from the last
# fixture_list started in [START, END).
fixture_count_in_slot() {
  local start="$1" end="$2" i n=0
  for i in "${!fs_ids[@]}"; do
    if [ "${fs_starts[$i]}" -ge "$start" ] && [ "${fs_starts[$i]}" -lt "$end" ]; then
      n=$(( n + 1 ))
    fi
  done
  echo "$n"
}

# fixture_index_in_slot START END -> prints the index into the fs_* arrays of
# the session in that slot (the caller has already established there is
# exactly one).
fixture_index_in_slot() {
  local start="$1" end="$2" i
  for i in "${!fs_ids[@]}"; do
    if [ "${fs_starts[$i]}" -ge "$start" ] && [ "${fs_starts[$i]}" -lt "$end" ]; then
      echo "$i"
      return 0
    fi
  done
  return 1
}

# fixture_verify_run ID -> checks the run completed with exit code 0, the
# fixture marker in its transcript and the pod-hostname proof (a run whose
# result was lost or forged cannot pass all three).
fixture_verify_run() {
  local id="$1" stask shost shostline
  request GET "/api/v1/sessions/$id" || return 1
  [ "$code" = "200" ] || { echo "REPORT: FAIL schedule: session $id detail returned $code: $body" >&2; return 1; }
  printf '%s' "$body" | grep -q '"status":"completed"' \
    || { echo "REPORT: FAIL schedule: session $id did not complete: $(printf '%s' "$body" | grep -o '"status":"[a-z]*"' | head -1)" >&2; return 1; }
  printf '%s' "$body" | grep -q '"exit_code":0' \
    || { echo "REPORT: FAIL schedule: session $id completed without exit code 0" >&2; return 1; }
  stask="$(printf '%s' "$body" | grep -o '"task_id":"[0-9a-f-]\{36\}"' | head -1 | cut -d'"' -f4)"
  shostline="$(printf '%s' "$body" | grep -o "$fixture_marker host=[^\"\\\\]*" | head -1)"
  shost="${shostline##*host=}"
  if [ -z "$shost" ]; then
    echo "REPORT: FAIL schedule: session $id transcript has no marker line ($fixture_marker host=...)" >&2
    return 1
  fi
  if [ "${shost#alcove-task-$stask}" = "$shost" ]; then
    echo "REPORT: FAIL schedule: session $id ran on '$shost', want pod prefix alcove-task-$stask" >&2
    return 1
  fi
  return 0
}

# fixture_wait_run ID TIMEOUT -> polls the run until it leaves "running" (a
# real pod is still starting when the session first appears in the list;
# verifying at that point would read a run in flight and fail) or the
# deadline passes.
fixture_wait_run() {
  local id="$1" tmo="$2" deadline st
  deadline=$(( SECONDS + tmo ))
  while :; do
    request GET "/api/v1/sessions/$id" || return 1
    [ "$code" = "200" ] || { echo "REPORT: FAIL schedule: session $id detail returned $code: $body" >&2; return 1; }
    st="$(printf '%s' "$body" | grep -o '"status":"[a-z]*"' | head -1 | cut -d'"' -f4)"
    if [ "$st" != "running" ]; then
      return 0
    fi
    if [ "$SECONDS" -ge "$deadline" ]; then
      echo "REPORT: FAIL schedule: session $id still running after ${tmo}s" >&2
      return 1
    fi
    sleep "$poll_interval"
  done
}

# fixture_bulk_delete IDS_FILE -> deletes the fixture sessions named in the
# file (one id per line) through the bulk endpoint (DELETE /api/v1/sessions
# with an ids list), 100 ids per call: pruning a quiet week's history one
# delete at a time is a thousand requests; in bulk it is a handful. The
# endpoint deletes terminal sessions only — anything still running is left
# for the walk's pending logic or a later run. Sets bulk_deleted to the
# count the Bridge reports; a refused chunk is reported, not fatal, because
# pruning is housekeeping and must never mask the verdict of the walk.
fixture_bulk_delete() {
  bulk_deleted=0
  local ids_file="$1" chunk_file id n=0
  chunk_file="$(mktemp)"
  while IFS= read -r id; do
    [ -n "$id" ] || continue
    printf '%s\n' "$id" >> "$chunk_file"
    n=$(( n + 1 ))
    if [ "$(( n % 100 ))" = "0" ]; then
      fixture_bulk_chunk "$chunk_file"
      : > "$chunk_file"
    fi
  done < "$ids_file"
  [ -s "$chunk_file" ] && fixture_bulk_chunk "$chunk_file"
  rm -f "$chunk_file"
}

fixture_bulk_chunk() { # FILE with one id per line -> adds to bulk_deleted
  local json id first=1 dc
  json='{"ids":['
  while IFS= read -r id; do
    [ -n "$id" ] || continue
    if [ "$first" = "1" ]; then first=0; else json+=","; fi
    json+="\"$id\""
  done < "$1"
  json+=']}'
  request DELETE /api/v1/sessions "$json"
  if [ "$code" = "200" ]; then
    dc="$(printf '%s' "$body" | grep -o '"deleted_count":[0-9]*' | head -1 | cut -d: -f2-)"
    [ -n "$dc" ] && bulk_deleted=$(( bulk_deleted + dc ))
  else
    echo "REPORT: FAIL schedule: bulk delete returned $code: $body" >&2
  fi
}

# fixture_prune BEFORE_EPOCH -> deletes every listed fixture run that
# started before BEFORE_EPOCH: terminal ones in bulk through the bulk
# endpoint, the rare still-running old one cancelled and deleted on its own
# (the bulk endpoint takes terminal sessions only). Sets pruned to the
# count gone. Nothing of the team's is touched: the agent= filter means
# only fixture sessions were ever listed.
fixture_prune() {
  pruned=0
  local before="$1" i ids_file
  ids_file="$(mktemp)"
  for i in "${!fs_ids[@]}"; do
    [ "${fs_starts[$i]}" -lt "$before" ] || continue
    if [ "${fs_statuss[$i]}" = "running" ]; then
      request DELETE "/api/v1/sessions/${fs_ids[$i]}" || true
      request DELETE "/api/v1/sessions/${fs_ids[$i]}?action=delete" || true
      [ "$code" = "200" ] && pruned=$(( pruned + 1 ))
    else
      printf '%s\n' "${fs_ids[$i]}" >> "$ids_file"
    fi
  done
  fixture_bulk_delete "$ids_file"
  rm -f "$ids_file"
  pruned=$(( pruned + bulk_deleted ))
}

# write_state CHECKED_UNTIL VERSION -> atomically replaces the state file.
# It carries the schedule-survival check between runs: the newest slot this
# run verified or forgave, and the version the install ran while doing so.
# The state is written on failure too — through the last verified slot — so
# a failing slot is re-judged, not stuck in front of every later release.
write_state() {
  local tmp="${state_file}.tmp"
  printf 'checked_until=%s\nversion=%s\n' "$1" "$2" > "$tmp" && mv "$tmp" "$state_file"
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
    # The line-3/9 fixture runs: cleaned by id, since their prompts carry
    # no suite marker. A still-running one (a cut-off timeout run) is
    # cancelled first, exactly like cleanup_sessions does for the marked
    # ones. Each entry carries its owning check, so a delete failure
    # reports (and decides) per check: while a check is on the report-only
    # list the cleanup of its own run is report only too — an unremoved
    # run must not block a release through a check that decides nothing
    # yet — and a failure of a deciding check's cleanup decides with no
    # further change.
    local entry id owner st cleanup_ro_failed=0 cleanup_dec_failed=0
    for entry in $owned_agent_ids; do
      id="${entry%%:*}"; owner="${entry##*:}"
      request GET "/api/v1/sessions/$id" || { if is_report_only "$owner"; then cleanup_ro_failed=1; else cleanup_dec_failed=1; fi; continue; }
      st="$(printf '%s' "$body" | grep -o '"status":"[a-z]*"' | head -1 | cut -d'"' -f4)"
      # Why a failed run failed belongs in the suite output, not only in a
      # Bridge someone has to log into: dump the recorded state and the
      # transcript and proxy-log tails before the delete makes them unreadable.
      if [ -n "$st" ] && [ "$st" != "completed" ]; then
        fail_detail "$id" "$owner"
      fi
      if [ "$st" = "running" ]; then
        request DELETE "/api/v1/sessions/$id" || true
      fi
      request DELETE "/api/v1/sessions/$id?action=delete" || true
      if [ "$code" != "200" ]; then
        if is_report_only "$owner"; then cleanup_ro_failed=1; else cleanup_dec_failed=1; fi
      fi
    done
    if [ "$cleanup_ro_failed" = "1" ]; then
      report FAIL cleanup "a fixture run of a report-only check was not removed (report only, like the check that owns the run: see log above)"
      report_only_fail 1
    fi
    if [ "$cleanup_dec_failed" = "1" ]; then
      report FAIL cleanup "a fixture run was not removed (see log above)"
      if [ "$mode" = decide ]; then rc=1; fi
    fi
    # The line-4 dummy credential: created by the check, removed here
    # when the check did not reach its own cleanup. credential-run is a
    # deciding check, so a credential left behind is a failure that
    # blocks the release, like any other leftover.
    if [ -n "$owned_cred_id" ]; then
      request DELETE "/api/v1/credentials/$owned_cred_id" || true
      if [ "$code" != "200" ]; then
        report FAIL cleanup "the test credential was not removed (see log above)"
        if [ "$mode" = decide ]; then rc=1; fi
      fi
    fi
    # The Bridge has no token-revocation endpoint; the token expires on its
    # own (8 hours). Sign out = discard it here, and it is masked out of all
    # output by mask() anyway.
    token=""
  fi
  rm -f "$bodyfile" "$datafile" "$authfile" "$gitlabauthfile"
  echo "REPORT: staging-work checks: $(( ${work_total:-0} - work_failures - work_skips - ${report_only_failures:-0} )) passed, $work_failures failed, $work_skips skipped"
  if [ "${report_only_failures:-0}" -gt 0 ]; then
    echo "REPORT: staging-work report-only checks: $report_only_failures failed (report only: a check not yet proven on the real staging decides nothing yet)"
  fi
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

# work_total counts checks as they start (skips included), so the summary
# reports what this run actually did instead of a fixed total it may never
# have reached.
work_total=0

# 1. Sign in (with its own deadline: a wedged login must not eat the
# request budget of the steps after it).
work_total=$(( work_total + 1 ))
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
work_total=$(( work_total + 1 ))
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
work_total=$(( work_total + 1 ))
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
work_total=$(( work_total + 1 ))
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
work_total=$(( work_total + 1 ))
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
work_total=$(( work_total + 1 ))
report PASS sign-out "token discarded (the Bridge has no revocation endpoint; it expires on its own)"

# 7. A schedule fires by itself, on time, once per slot. The fixture agent
# (staging-tests/fixtures/) carries a */5 cron; the suite attaches its
# repository, waits for the syncer to create the schedule, and then proves a
# slot fires with no dispatch from anyone: exactly one run for the slot,
# completing on a real pod. The attachment is permanent by design: the
# schedule must live across releases for check 8 to have anything to count.
work_total=$(( work_total + 1 ))
if [ -z "$fixture_repo_url" ]; then
  report SKIP schedule-fires "no fixture repository configured (ALCOVE_SUITE_FIXTURE_REPO_URL unset)"
  work_skips=$(( work_skips + 1 ))
else
  request GET /api/v1/user/settings/agent-repos
  if [ "$code" != "200" ]; then
    report FAIL schedule-fires "agent repos list returned $code: $body"
    note_work_result 1 schedule-fires
    work_exit
  fi
  if printf '%s' "$body" | grep -q "\"name\":\"$fixture_entry_name\""; then
    : # Already attached by an earlier run; the schedule is live already.
  else
    fixture_entry="$(printf '{"url":"%s","ref":"%s","name":"%s"}' \
      "$fixture_repo_url" "$fixture_repo_ref" "$fixture_entry_name")"
    repos_json="$body"
    if printf '%s' "$repos_json" | grep -q '"repos":null'; then
      new_json="$(printf '{"repos":[%s]}' "$fixture_entry")"
    else
      head_json="${repos_json%??}" # strip the closing ]} the Go encoder writes
      case "$head_json" in
        *\[) new_json="$head_json$fixture_entry]}" ;;
        *)   new_json="$head_json,$fixture_entry]}" ;;
      esac
    fi
    request PUT /api/v1/user/settings/agent-repos "$new_json"
    if [ "$code" != "200" ]; then
      report FAIL schedule-fires "agent repos update returned $code: $body"
      note_work_result 1 schedule-fires
      work_exit
    fi
    # The PUT triggers an async sync; this forces a synchronous one so the
    # schedule exists by the time the call returns.
    request POST /api/v1/agent-definitions/sync
    if [ "$code" != "200" ]; then
      report FAIL schedule-fires "agent sync returned $code: $body"
      note_work_result 1 schedule-fires
      work_exit
    fi
  fi

  # The synced schedule must exist and be enabled.
  sched_seen=0
  deadline=$(( SECONDS + schedule_sync_timeout ))
  while [ "$SECONDS" -lt "$deadline" ]; do
    request GET /api/v1/schedules || true
    if [ "$code" = "200" ] && \
       sched_obj="$(printf '%s' "$body" | grep -o "\"name\":\"$fixture_agent\"[^}]*")" && \
       [ -n "$sched_obj" ]; then
      sched_seen=1
      break
    fi
    sleep "$poll_interval"
  done
  if [ "$sched_seen" != "1" ]; then
    report FAIL schedule-fires "fixture schedule did not appear within ${schedule_sync_timeout}s"
    note_work_result 1 schedule-fires
    work_exit
  fi
  if ! printf '%s' "$sched_obj" | grep -q '"enabled":true'; then
    report FAIL schedule-fires "fixture schedule exists but is not enabled: $sched_obj"
    note_work_result 1 schedule-fires
    work_exit
  fi

  # Wait for a slot to fire on its own: a session with the fixture agent's
  # task_name that did not exist when we started looking.
  fixture_list 0 || { report FAIL schedule-fires "could not list fixture sessions"; note_work_result 1 schedule-fires; work_exit; }
  pre_ids=" ${fs_ids[*]-} "
  wait_start="$(date -u +%s)"
  new_id="" new_start=""
  deadline=$(( SECONDS + schedule_fire_timeout ))
  while [ -z "$new_id" ] && [ "$SECONDS" -lt "$deadline" ]; do
    fixture_list "$wait_start" || true
    for i in "${!fs_ids[@]}"; do
      case "$pre_ids" in *" ${fs_ids[$i]} "*) ;; *)
        new_id="${fs_ids[$i]}"
        new_start="${fs_starts[$i]}"
        break ;;
      esac
    done
    [ -n "$new_id" ] || sleep "$poll_interval"
  done
  if [ -z "$new_id" ]; then
    report FAIL schedule-fires "no slot fired within ${schedule_fire_timeout}s"
    note_work_result 1 schedule-fires
    work_exit
  fi
  slot_start=$(( new_start / fixture_slot * fixture_slot ))
  if [ $(( new_start - slot_start )) -gt "$schedule_slack" ]; then
    report FAIL schedule-fires "slot fired late: $(( new_start - slot_start ))s into its slot (slack ${schedule_slack}s)"
    note_work_result 1 schedule-fires
    work_exit
  fi

  # The run must finish cleanly with the pod-hostname proof. It is still
  # starting when it first appears in the list, so wait for it to leave
  # "running" before verifying.
  if ! fixture_wait_run "$new_id" "$schedule_fire_timeout"; then
    report FAIL schedule-fires "the fired run (slot $slot_start) never finished: see above"
    note_work_result 1 schedule-fires
    work_exit
  fi
  if ! fixture_verify_run "$new_id"; then
    report FAIL schedule-fires "the fired run (slot $slot_start) did not verify: see above"
    note_work_result 1 schedule-fires
    work_exit
  fi

  # Exactly once per slot: only when the whole slot has passed can the
  # count be final, so wait for the slot to end and re-count.
  slot_end=$(( slot_start + fixture_slot ))
  while [ "$(date -u +%s)" -lt "$(( slot_end + 5 ))" ]; do
    sleep "$poll_interval"
  done
  fixture_list "$slot_start" || { report FAIL schedule-fires "could not re-list fixture sessions"; note_work_result 1 schedule-fires; work_exit; }
  n_in_slot="$(fixture_count_in_slot "$slot_start" "$slot_end")"
  if [ "$n_in_slot" != "1" ]; then
    report FAIL schedule-fires "slot $slot_start has $n_in_slot runs, want exactly 1"
    note_work_result 1 schedule-fires
    work_exit
  fi
  report PASS schedule-fires "slot $slot_start fired once, on time, completed on a real pod"
fi

# 8. A schedule survives a release. Every expected slot inside the judged
# window produced exactly one run — none missed, none doubled — and every
# run finished with its result. A slot's count is final once its start
# plus the dispatch slack has passed: dispatch lands inside that window,
# so no run can join the slot after it and a no-show is a miss — the
# slot does not have to be fully closed first, and "missed" never waits
# for the stuck-after rule. A run still in flight in a judged slot is
# fine: it is counted, and judged pending or stuck by the stuck-after
# rule. The window is bounded: from the last verified slot, or one hour
# ago when that is older, through the newest slot whose count is final.
# The deploy's own slot and the one after it are waited for and judged by
# this very run — the suite starts a minute or so after the deploy, and
# those are the slots a release can miss or double, so they must not be
# left to be forgiven by the next release. Slots
# older than the window, and slots from before this version's own deploy,
# are never judged: they are not this release's to answer for, so one
# missed slot cannot block every later release including its own fix; the
# deploy time (ALCOVE_SUITE_DEPLOYED_AT, required) draws that line. Their
# runs are pruned in bulk, not one request at a time. The state is written
# even when the walk fails — through the last slot it verified — so the
# failing slot is re-judged while it stays inside the window and forgiven
# once it leaves it: a rerun of the same version never waves a failure
# through. On a release crossing (the state carries a different version)
# the run in flight across the Bridge replacement must exist and must have
# finished with its result; until it has, the state keeps the old version,
# so a failed crossing fails the rerun too.
work_total=$(( work_total + 1 ))
if [ -z "$fixture_repo_url" ]; then
  report SKIP schedule-survives "no fixture repository configured (ALCOVE_SUITE_FIXTURE_REPO_URL unset)"
  work_skips=$(( work_skips + 1 ))
elif [ -z "$state_file" ]; then
  report SKIP schedule-survives "no state file configured (ALCOVE_SUITE_STATE_FILE unset); nothing recorded"
  work_skips=$(( work_skips + 1 ))
elif [ -z "$deployed_at" ]; then
  report SKIP schedule-survives "no deploy time recorded (ALCOVE_SUITE_DEPLOYED_AT unset); a version cannot be held to slots from before its own deploy"
  work_skips=$(( work_skips + 1 ))
else
  now="$(date -u +%s)"
  # The newest settled slot, for the first observation's baseline only:
  # its whole length plus the dispatch slack must be in the past.
  verify_floor=$(( (now - schedule_slack - fixture_slot) / fixture_slot * fixture_slot ))
  # The earliest slot this version answers for: the one before its own deploy.
  # Everything older was served by a previous version — a fix released inside
  # the judged window must not be blocked by the very slot it fixes — so it is
  # forgiven exactly like the pre-window slots, never judged and pruned.
  deploy_floor=$(( deployed_at / fixture_slot * fixture_slot - fixture_slot ))
  [ "$deploy_floor" -ge 0 ] || deploy_floor=0
  if [ ! -f "$state_file" ]; then
    # First observation: nothing to compare against yet. Everything that has
    # already closed is baseline, pruned in bulk; counting starts here.
    if ! fixture_list 0; then
      report FAIL schedule-survives "could not list fixture sessions"
      note_work_result 1 schedule-survives
      work_exit
    fi
    fixture_prune "$verify_floor"
    write_state "$verify_floor" "$ALCOVE_EXPECTED_VERSION" \
      || { report FAIL schedule-survives "cannot write state file $state_file"; note_work_result 1 schedule-survives; work_exit; }
    report PASS schedule-survives "first observation: counting from slot $verify_floor ($pruned old run(s) pruned in bulk)"
  else
    checked_until="$(sed -n 's/^checked_until=//p' "$state_file" | head -1)"
    old_version="$(sed -n 's/^version=//p' "$state_file" | head -1)"
    case "${checked_until:-}" in ''|*[!0-9]*)
      report FAIL schedule-survives "state file $state_file carries no readable checked_until"
      note_work_result 1 schedule-survives
      work_exit ;;
    esac
    # The deploy's own slot and the one after it are this release's to
    # answer for — exactly the slots a release can miss or double — and a
    # slot's count is final once its start plus the dispatch slack has
    # passed, not its whole length. The suite starts a minute or so after
    # the deploy, so wait (one slot plus the slack at most) until both
    # reach that point before listing: those two slots are always judged
    # by the release's own suite run, never forgiven by the next release.
    # A run still going there is fine: it is counted, and the stuck-after
    # rule below judges it. A deploy time in the future would never
    # settle, so the wait is capped and fails instead of hanging.
    count_final_at=$(( deploy_floor + 2 * fixture_slot + schedule_slack ))
    # A past deploy needs at most one slot plus the slack to settle; the
    # cap adds a small margin (poll_interval may be fractional).
    wait_cap=$(( now + schedule_slack + 2 * fixture_slot + 2 ))
    while [ "$now" -lt "$count_final_at" ]; do
      if [ "$now" -ge "$wait_cap" ]; then
        report FAIL schedule-survives "the deploy time ($deployed_at) is not in the past: its own slots can never be judged"
        note_work_result 1 schedule-survives
        work_exit
      fi
      sleep "$poll_interval"
      now="$(date -u +%s)"
    done
    # The newest slot whose count is final: its start plus the dispatch
    # slack is in the past.
    count_floor=$(( (now - schedule_slack) / fixture_slot * fixture_slot ))
    # The walk's lower bound: a bounded window that surely contains the
    # deploy. Slots before it are never judged; their runs are pruned in bulk.
    window_start=$(( now - judge_window ))
    [ "$window_start" -gt 0 ] || window_start=0
    window_start=$(( window_start / fixture_slot * fixture_slot ))
    if ! fixture_list 0; then
      report FAIL schedule-survives "could not list fixture sessions"
      note_work_result 1 schedule-survives
      work_exit
    fi
    # What this run judges: the window, or the last verified slot when that
    # is more recent — and never anything from before this version's own
    # deploy. Everything older is forgiven, never re-judged.
    judge_from="$checked_until"
    [ "$judge_from" -ge "$window_start" ] || judge_from="$window_start"
    [ "$judge_from" -ge "$deploy_floor" ] || judge_from="$deploy_floor"
    crossed=""
    crossed_note=""
    if [ "$old_version" != "$ALCOVE_EXPECTED_VERSION" ]; then
      crossed=" release crossed $old_version -> $ALCOVE_EXPECTED_VERSION;"
      # A release crossing must show the run that was in flight across the
      # replacement: the fixture sleeps well past half its slot (a run is
      # always in flight), so exactly one recent run should have been live
      # when the new Bridge took over. Only runs that started within one
      # fixture timeout before the deploy can have been in flight across it,
      # so the search never fetches the whole window's history one by one.
      d_at="$deployed_at"
      crossed_id=""
      crossed_start=""
      for i in "${!fs_ids[@]}"; do
        [ "${fs_starts[$i]}" -le "$d_at" ] || continue
        [ "${fs_starts[$i]}" -ge "$(( d_at - fixture_timeout ))" ] || continue
        if [ "${fs_statuss[$i]}" = "running" ]; then
          crossed_id="${fs_ids[$i]}"; crossed_start="${fs_starts[$i]}"; break
        fi
        request GET "/api/v1/sessions/${fs_ids[$i]}" || continue
        [ "$code" = "200" ] || continue
        fin="$(printf '%s' "$body" | grep -o '"finished_at":"[^"]*"' | head -1 | cut -d'"' -f4)"
        [ -n "$fin" ] || continue
        fts="${fin%Z}"; fts="${fts%.*}"; fts="${fts/T/ }"
        fe="$(date -u -d "$fts" +%s)" || continue
        if [ "$fe" -gt "$d_at" ]; then
          crossed_id="${fs_ids[$i]}"; crossed_start="${fs_starts[$i]}"; break
        fi
      done
      if [ -z "$crossed_id" ]; then
        fixture_prune "$window_start"
        # Keep the old version in the state until the crossing has passed:
        # with the new version recorded, a rerun would see old equal to new
        # and skip the crossing check, waving the failure through.
        write_state "$checked_until" "$old_version" || true
        report FAIL schedule-survives "no fixture run was in flight across the replacement (deploy at $(date -u -d "@$d_at" +%Y-%m-%dT%H:%M:%SZ));$crossed $pruned pre-window run(s) pruned in bulk"
        note_work_result 1 schedule-survives
        work_exit
      fi
      # The crossed run must still finish, with its result: it was
      # dispatched by the old Bridge and has to complete on the new one.
      if ! fixture_wait_run "$crossed_id" "$schedule_fire_timeout" || \
         ! fixture_verify_run "$crossed_id"; then
        fixture_prune "$window_start"
        # Same as above: the crossing has not passed, so the state keeps the
        # old version and the rerun judges the crossing again.
        write_state "$checked_until" "$old_version" || true
        report FAIL schedule-survives "the run in flight across the replacement ($crossed_id, slot $crossed_start) did not finish with its result: see above;$crossed $pruned pre-window run(s) pruned in bulk"
        note_work_result 1 schedule-survives
        work_exit
      fi
      crossed_note=" run $crossed_id was in flight across the replacement and finished with its result;"
    fi
    if [ "$judge_from" -ge "$count_floor" ]; then
      # Nothing this version answers for has a final count yet (the deploy is
      # recent, or the last run already verified everything): the forgiven
      # slots are pruned and the state advances past them.
      fixture_prune "$(( judge_from + fixture_slot ))"
      write_state "$judge_from" "$ALCOVE_EXPECTED_VERSION" \
        || { report FAIL schedule-survives "cannot write state file $state_file"; note_work_result 1 schedule-survives; work_exit; }
      report PASS schedule-survives "no slots to judge yet for this version (forgiven through slot $judge_from;$crossed$crossed_note)"
    else
      fail_detail=""
      pending=0
      slots_verified=0
      verified_until="$judge_from"
      for (( b = judge_from + fixture_slot; b <= count_floor; b += fixture_slot )); do
        n_in_slot="$(fixture_count_in_slot "$b" "$(( b + fixture_slot ))")"
        if [ "$n_in_slot" = "0" ]; then
          # Every judged slot's count is final (its start plus the slack
          # has passed), so an empty slot is a miss right now: "missed"
          # never waits for the stuck-after rule.
          fail_detail="slot $b has no run (missed)"
          break
        fi
        if [ "$n_in_slot" != "1" ]; then
          fail_detail="slot $b has $n_in_slot runs, want exactly 1 (doubled)"
          break
        fi
        slot_idx="$(fixture_index_in_slot "$b" "$(( b + fixture_slot ))")"
        if [ -z "$slot_idx" ]; then
          fail_detail="slot $b: the counted session vanished from the list"
          break
        fi
        slot_id="${fs_ids[$slot_idx]}"
        slot_status="${fs_statuss[$slot_idx]}"
        if [ "$slot_status" = "running" ]; then
          # Still in flight: young runs are pending, old ones are stuck —
          # a run that was in progress across a Bridge replacement and
          # never came back ends up here, as does its slot never appearing.
          if [ $(( now - b )) -gt "$schedule_stuck_after" ]; then
            fail_detail="slot $b is still running ${schedule_stuck_after}s+ after its slot (stuck)"
          else
            pending=1
          fi
          break
        fi
        if ! fixture_verify_run "$slot_id"; then
          fail_detail="slot $b did not verify (see above)"
          break
        fi
        verified_until="$b"
        slots_verified=$(( slots_verified + 1 ))
      done
      if [ -n "$fail_detail" ]; then
        # The state still advances through the last verified slot: the
        # failing slot is re-judged on the next run while it stays inside
        # the window, and forgiven once it is older than the window.
        fixture_prune "$(( verified_until + fixture_slot ))"
        write_state "$verified_until" "$ALCOVE_EXPECTED_VERSION" \
          || { report FAIL schedule-survives "cannot write state file $state_file"; note_work_result 1 schedule-survives; work_exit; }
        report FAIL schedule-survives "$fail_detail;$crossed verified through slot $verified_until, $pruned run(s) pruned in bulk"
        note_work_result 1 schedule-survives
        work_exit
      fi
      # Prune what the walk verified (and everything older, already
      # forgiven); pending slots' runs stay for the next run. Nothing of
      # the team's is touched: the agent= filter means only fixture
      # sessions were ever listed.
      fixture_prune "$(( verified_until + fixture_slot ))"
      write_state "$verified_until" "$ALCOVE_EXPECTED_VERSION" \
        || { report FAIL schedule-survives "cannot write state file $state_file"; note_work_result 1 schedule-survives; work_exit; }
      if [ "$pending" = "1" ]; then
        report PASS schedule-survives "$slots_verified slot(s) verified, $pruned run(s) pruned in bulk; newer slots pending (verified through slot $verified_until;$crossed$crossed_note)"
      else
        report PASS schedule-survives "$slots_verified slot(s) verified, $pruned run(s) pruned in bulk (verified through slot $verified_until;$crossed$crossed_note)"
      fi
    fi
  fi
fi

# 9. A timeout and a failing run are recorded as such. Two fixture runs:
# the timeout fixture sleeps 600 s against its 180 s timeout, the fail
# fixture prints its marker and exits 7. The session record must say
# "timeout" for the one and "error" with exit code 7 for the other, and
# both transcripts must carry the marker with the pod-hostname proof.
# The timeout run's exit code is not judged: the pod is killed at the
# timeout, so the code it reports is a kill signal's; its proof is the
# state plus the partial transcript its run left behind.
# Report only for now (see the list above): a failure here is reported
# with its tag and counted, decides nothing, and the check after it
# still runs — with whatever runs this check did produce.
work_total=$(( work_total + 1 ))
if [ -z "$fixture_repo_url" ]; then
  report SKIP timeout-failure "no fixture repository configured (ALCOVE_SUITE_FIXTURE_REPO_URL unset)"
  work_skips=$(( work_skips + 1 ))
else
  line9_ok=1
  timeout_session=""
  timeout_note=""
  if timeout_session="$(agent_run timeout-failure "$timeout_agent")"; then
    owned_agent_ids="$owned_agent_ids $timeout_session:timeout-failure"
    if agent_wait_terminal timeout-failure "$timeout_session" "$timeout_run_wait" && \
       verify_session_state timeout-failure "$timeout_session" timeout "$timeout_marker start"; then
      # The run's real duration and what the record shows of its
      # aftermath: started_at to finished_at, and whether the run's own
      # final report had landed by then. An exit code in the record
      # means the pod's own report was in; a timeout with none was
      # marked by the dispatcher's reconcile pass alone, so the pod may
      # still have been going. The API shows no pod or task state
      # beyond the session record; this is the closest it comes.
      if t_s="$(rfc3339_epoch "$(printf '%s' "$body" | grep -o '"started_at":"[^"]*"' | head -1 | cut -d'"' -f4)")" && \
         t_f="$(rfc3339_epoch "$(printf '%s' "$body" | grep -o '"finished_at":"[^"]*"' | head -1 | cut -d'"' -f4)")"; then
        timeout_note="; the timeout run lasted $(( t_f - t_s ))s end to end (started_at to finished_at)"
        t_exit="$(printf '%s' "$body" | grep -o '"exit_code":[0-9-]\+' | head -1 | cut -d: -f2-)"
        if [ -n "$t_exit" ]; then
          timeout_note+=", exit code $t_exit in the record (the pod's own final report had landed)"
        else
          timeout_note+=", no exit code in the record (only the reconcile pass marked the timeout, so the pod may still have been going; the API shows no pod state beyond the session record)"
        fi
      else
        timeout_note="; the timeout run's started_at/finished_at were not both readable in its record"
      fi
    else
      report FAIL timeout-failure "the timeout run was not recorded as a timeout: see above"
      line9_ok=0
    fi
  else
    report FAIL timeout-failure "could not dispatch the timeout fixture"
    line9_ok=0
  fi
  fail_session=""
  if [ "$line9_ok" = 1 ]; then
    if fail_session="$(agent_run timeout-failure "$fail_agent")"; then
      owned_agent_ids="$owned_agent_ids $fail_session:timeout-failure"
      if ! agent_wait_terminal timeout-failure "$fail_session" "$fail_run_wait" || \
         ! verify_session_state timeout-failure "$fail_session" error "$fail_marker" 7; then
        report FAIL timeout-failure "the fail run was not recorded as a failure with its exit code: see above"
        line9_ok=0
      fi
    else
      report FAIL timeout-failure "could not dispatch the fail fixture"
      line9_ok=0
    fi
  fi
  if [ "$line9_ok" = 1 ]; then
    report PASS timeout-failure "timeout run $timeout_session recorded as timeout, fail run $fail_session recorded as error with exit code 7${timeout_note}"
  else
    check_failed timeout-failure
  fi
fi

# 10. Transcripts are saved and readable afterwards. After a real
# sign-out (the token is discarded) and a fresh sign-in, the line-9
# runs' transcripts must still be readable — the timeout run's partial
# transcript included — through the static transcript endpoint and the
# session detail. Transcripts must not depend on the login that
# dispatched the run. Whatever line 9 produced is read: the check runs
# even when line 9 failed, on the runs that did land (it skips only
# when line 9 produced none). Report only for now, like line 9.
# The runs from the executable lines join the list this check reads
# when those lines land.
work_total=$(( work_total + 1 ))
if [ -z "$fixture_repo_url" ]; then
  report SKIP transcripts "no fixture repository configured (ALCOVE_SUITE_FIXTURE_REPO_URL unset)"
  work_skips=$(( work_skips + 1 ))
elif [ -z "$timeout_session" ] && [ -z "$fail_session" ]; then
  report SKIP transcripts "no line-9 runs to read this pass"
  work_skips=$(( work_skips + 1 ))
else
  line10_ok=1
  token=""
  request POST /api/v1/auth/login \
    "$(printf '{"username":"%s","password":"%s"}' "$(json_escape "$user")" "$(json_escape "$pass")")" \
    "$login_timeout"
  if [ "$code" != "200" ]; then
    report FAIL transcripts "fresh sign-in after sign-out returned $code: $body"
    line10_ok=0
  else
    token="$(printf '%s' "$body" | grep -o '"token":"[^"]*"' | head -1 | cut -d'"' -f4)"
    if [ -z "$token" ]; then
      report FAIL transcripts "fresh sign-in response carried no token: $body"
      line10_ok=0
    fi
  fi
  if [ "$line10_ok" = 1 ]; then
    readable=1
    if [ -n "$timeout_session" ] && \
       ! transcript_readable "$timeout_session" "$timeout_marker start"; then
      readable=0
    fi
    if [ -n "$fail_session" ] && ! transcript_readable "$fail_session" "$fail_marker"; then
      readable=0
    fi
    # The session detail carries the transcript too: the dashboard reads
    # that route, so it is asserted beside the static endpoint. Each run is
    # checked against its own marker, so two swapped transcripts fail here
    # as well as in transcript_readable above.
    for pair in "$timeout_session:$timeout_marker start" "$fail_session:$fail_marker"; do
      id="${pair%%:*}"
      marker="${pair#*:}"
      [ -n "$id" ] || continue
      if ! request GET "/api/v1/sessions/$id"; then
        report FAIL transcripts "detail for $id unreachable: see above"
        line10_ok=0
        continue
      fi
      if [ "$code" != "200" ]; then
        report FAIL transcripts "detail for $id returned $code: $body"
        line10_ok=0
        continue
      fi
      if ! printf '%s' "$body" | grep -q "$marker"; then
        report FAIL transcripts "detail of $id carries no marker line ($marker) in its transcript"
        line10_ok=0
        continue
      fi
    done
    if [ "$readable" != "1" ]; then
      report FAIL transcripts "a transcript was not readable after sign-out and re-sign-in: see above"
      line10_ok=0
    fi
    # The line-9 sessions are this suite's own; deleted here so the check
    # proves the delete path on its pass route (finish() covers a failed
    # run). The fixture schedule's runs stay: they must live across
    # releases for check 8 to count.
    if [ "$line10_ok" = 1 ]; then
      for id in $timeout_session $fail_session; do
        [ -n "$id" ] || continue
        request DELETE "/api/v1/sessions/$id?action=delete"
        if [ "$code" != "200" ]; then
          report FAIL transcripts "delete of $id returned $code: $body"
          line10_ok=0
          continue
        fi
        owned_agent_ids="${owned_agent_ids// $id:timeout-failure/}"
        owned_agent_ids="${owned_agent_ids/$id:timeout-failure/}"
      done
    fi
    if [ "$line10_ok" = 1 ]; then
      report PASS transcripts "the line-9 transcripts read after sign-out and re-sign-in through both endpoints, then deleted"
    fi
  fi
  if [ "$line10_ok" != 1 ]; then
    check_failed transcripts
  fi
fi

# 11. A run from a downloaded executable, with args and env (goal line 3).
# The exec fixture agent downloads receiver.sh from the fixture branch —
# a raw file over https, no release machinery and no credential — and the
# check asserts the executable saw the configured args and env by what it
# echoed into the transcript: every arg on its own line between the
# markers, and the env marker. The run's state must be "completed" with
# exit code 0, and the marker line carries the pod-hostname proof like
# every other run. Report only for now (see the list above): it starts on
# the list and comes off once it has passed on the real staging.
work_total=$(( work_total + 1 ))
if [ -z "$fixture_repo_url" ]; then
  report SKIP executable-run "no fixture repository configured (ALCOVE_SUITE_FIXTURE_REPO_URL unset)"
  work_skips=$(( work_skips + 1 ))
else
  line3_ok=1
  exec_session=""
  if exec_session="$(agent_run executable-run "$exec_agent")"; then
    owned_agent_ids="$owned_agent_ids $exec_session:executable-run"
    if agent_wait_terminal executable-run "$exec_session" "$exec_run_wait" && \
       verify_session_state executable-run "$exec_session" completed "$exec_marker" 0; then
      # Args and env: the executable echoes every configured arg between
      # the markers and the configured env, and all of it lands in the
      # run's transcript (the session detail carries it, as check 10
      # proves for the other fixtures). A missing line means the args or
      # env did not reach the executable.
      if ! request GET "/api/v1/sessions/$exec_session"; then
        report FAIL executable-run "detail of $exec_session unreachable: see above"
        line3_ok=0
      elif [ "$code" != "200" ]; then
        report FAIL executable-run "detail of $exec_session returned $code: $body"
        line3_ok=0
      else
        for want in \
          "$exec_marker arg: --marker" \
          "$exec_marker arg: $exec_marker" \
          "$exec_marker arg: arg-one" \
          "$exec_marker env: ALCOVE_SUITE_FIXTURE_ENV=$exec_env_marker"; do
          if ! printf '%s' "$body" | grep -qF "$want"; then
            report FAIL executable-run "transcript of $exec_session lacks '$want' (args or env did not reach the executable)"
            line3_ok=0
          fi
        done
      fi
    else
      report FAIL executable-run "the exec run did not record completed with its args and env: see above"
      line3_ok=0
    fi
  else
    report FAIL executable-run "could not dispatch the exec fixture: see above"
    line3_ok=0
  fi
  # The session is this suite's own; deleted here so the check proves the
  # delete path on its pass route (finish() covers a failed run).
  if [ "$line3_ok" = 1 ]; then
    request DELETE "/api/v1/sessions/$exec_session?action=delete"
    if [ "$code" != "200" ]; then
      report FAIL executable-run "delete of $exec_session returned $code: $body"
      line3_ok=0
    else
      owned_agent_ids="${owned_agent_ids// $exec_session:executable-run/}"
      owned_agent_ids="${owned_agent_ids/$exec_session:executable-run/}"
    fi
  fi
  if [ "$line3_ok" = 1 ]; then
    report PASS executable-run "the exec fixture ran as a pod with its args and env in the transcript, then deleted"
  else
    check_failed executable-run
  fi
fi

# 12. A stored Bridge credential reaches the run (goal line 4). The
# check is self-contained: it creates a dummy credential (fixed name,
# random marker value — never a real secret) through the Bridge's
# credential API, removes any leftover of the same name a failed pass
# may have left, dispatches the cred fixture agent — whose definition
# maps the credential into the run's environment on the
# direct_outbound raw-credential path — and asserts the value the
# executable echoed into the transcript is exactly the one stored. The
# run's state must be "completed" with exit code 0. Credential and
# session are both deleted on the pass route; finish() covers a failed
# run. Deciding: it passed on the real staging and is off the
# report-only list.
work_total=$(( work_total + 1 ))
if [ -z "$fixture_repo_url" ]; then
  report SKIP credential-run "no fixture repository configured (ALCOVE_SUITE_FIXTURE_REPO_URL unset)"
  work_skips=$(( work_skips + 1 ))
else
  line4a_ok=1
  cred_session=""
  cred_value="alcove-suite-cred-$(date +%s)-$$"
  # A leftover of the same name would make the create conflict, and a
  # stale value in it would fail the run's assertion for the wrong
  # reason: list the team's credentials, delete ours by name first.
  cred_leftover=""
  request GET /api/v1/credentials
  if [ "$code" = "200" ]; then
    cred_leftover="$(printf '%s' "$body" | grep -o '"id":"[^"]*"[^{]*"name":"'"$cred_name"'"' | head -1 | grep -o '"id":"[^"]*"' | cut -d'"' -f4)"
  else
    report FAIL credential-run "listing the team's credentials returned $code: $body"
    line4a_ok=0
  fi
  if [ -n "$cred_leftover" ]; then
    request DELETE "/api/v1/credentials/$cred_leftover"
    if [ "$code" != "200" ]; then
      report FAIL credential-run "a leftover test credential ($cred_leftover) could not be deleted: $code: $body"
      line4a_ok=0
    fi
  fi
  if [ "$line4a_ok" = 1 ]; then
    request POST /api/v1/credentials \
      "$(printf '{"name":"%s","provider":"generic","auth_type":"secret","credential":"%s"}' "$cred_name" "$cred_value")"
    if [ "$code" != "201" ]; then
      report FAIL credential-run "creating the test credential returned $code: $body"
      line4a_ok=0
    else
      owned_cred_id="$(printf '%s' "$body" | grep -o '"id":"[^"]*"' | head -1 | cut -d'"' -f4)"
    fi
  fi
  if [ "$line4a_ok" = 1 ]; then
    if cred_session="$(agent_run credential-run "$cred_agent")"; then
      owned_agent_ids="$owned_agent_ids $cred_session:credential-run"
      if agent_wait_terminal credential-run "$cred_session" "$cred_run_wait" && \
         verify_session_state credential-run "$cred_session" completed "$exec_marker" 0; then
        if ! request GET "/api/v1/sessions/$cred_session"; then
          report FAIL credential-run "detail of $cred_session unreachable: see above"
          line4a_ok=0
        elif [ "$code" != "200" ]; then
          report FAIL credential-run "detail of $cred_session returned $code: $body"
          line4a_ok=0
        elif ! printf '%s' "$body" | grep -qF \
          "$exec_marker env: ALCOVE_SUITE_STORED_CREDENTIAL=$cred_value"; then
          report FAIL credential-run "transcript of $cred_session lacks '$exec_marker env: ALCOVE_SUITE_STORED_CREDENTIAL=$cred_value' (the stored credential did not reach the run)"
          line4a_ok=0
        fi
      else
        report FAIL credential-run "the cred run did not record completed with the stored credential in its transcript: see above"
        line4a_ok=0
      fi
    else
      report FAIL credential-run "could not dispatch the cred fixture: see above"
      line4a_ok=0
    fi
  fi
  # The session and the credential are this suite's own; both deleted
  # here so the check proves the delete paths on its pass route
  # (finish() covers a failed run).
  if [ "$line4a_ok" = 1 ]; then
    request DELETE "/api/v1/sessions/$cred_session?action=delete"
    if [ "$code" != "200" ]; then
      report FAIL credential-run "delete of $cred_session returned $code: $body"
      line4a_ok=0
    else
      owned_agent_ids="${owned_agent_ids// $cred_session:credential-run/}"
      owned_agent_ids="${owned_agent_ids/$cred_session:credential-run/}"
    fi
    request DELETE "/api/v1/credentials/$owned_cred_id"
    if [ "$code" != "200" ]; then
      report FAIL credential-run "delete of the test credential returned $code: $body"
      line4a_ok=0
    else
      owned_cred_id=""
    fi
  fi
  if [ "$line4a_ok" = 1 ]; then
    report PASS credential-run "a stored Bridge credential reached the run verbatim, then run and credential deleted"
  else
    check_failed credential-run
  fi
fi

# 13. A k8s-secret: credential reference reaches the run (goal line 4,
# second variant). Not self-service: it needs a test key in a Secret the
# Bridge pod already reads, so the check SKIPs until the runner passes
# the reference and the expected value (ALCOVE_SUITE_K8S_SECRET_REF /
# ALCOVE_SUITE_K8S_CREDENTIAL_VALUE) and the k8s fixture agent's definition
# lands on the fixture branch naming that reference. With them, the
# check dispatches the fixture and asserts the key's value reached the
# run's environment, exactly like check 12. Report only for now.
work_total=$(( work_total + 1 ))
if [ -z "$fixture_repo_url" ]; then
  report SKIP k8s-cred-run "no fixture repository configured (ALCOVE_SUITE_FIXTURE_REPO_URL unset)"
  work_skips=$(( work_skips + 1 ))
elif [ -z "$k8s_secret_ref" ] || [ -z "$k8s_cred_value" ]; then
  report SKIP k8s-cred-run "no k8s-secret test key configured (ALCOVE_SUITE_K8S_SECRET_REF / ALCOVE_SUITE_K8S_CREDENTIAL_VALUE unset)"
  work_skips=$(( work_skips + 1 ))
else
  line4b_ok=1
  k8s_session=""
  if k8s_session="$(agent_run k8s-cred-run "$k8s_agent")"; then
    owned_agent_ids="$owned_agent_ids $k8s_session:k8s-cred-run"
    if agent_wait_terminal k8s-cred-run "$k8s_session" "$k8s_run_wait" && \
       verify_session_state k8s-cred-run "$k8s_session" completed "$exec_marker" 0; then
      if ! request GET "/api/v1/sessions/$k8s_session"; then
        report FAIL k8s-cred-run "detail of $k8s_session unreachable: see above"
        line4b_ok=0
      elif [ "$code" != "200" ]; then
        report FAIL k8s-cred-run "detail of $k8s_session returned $code: $body"
        line4b_ok=0
      elif ! printf '%s' "$body" | grep -qF \
        "$exec_marker env: ALCOVE_SUITE_K8S_CREDENTIAL=$k8s_cred_value"; then
        report FAIL k8s-cred-run "transcript of $k8s_session lacks '$exec_marker env: ALCOVE_SUITE_K8S_CREDENTIAL=$k8s_cred_value' (the secret key did not reach the run)"
        line4b_ok=0
      fi
    else
      report FAIL k8s-cred-run "the k8s-cred run did not record completed with the secret key in its transcript: see above"
      line4b_ok=0
    fi
  else
    report FAIL k8s-cred-run "could not dispatch the k8s fixture: see above"
    line4b_ok=0
  fi
  # The session is this suite's own; deleted here so the check proves
  # the delete path on its pass route (finish() covers a failed run).
  if [ "$line4b_ok" = 1 ]; then
    request DELETE "/api/v1/sessions/$k8s_session?action=delete"
    if [ "$code" != "200" ]; then
      report FAIL k8s-cred-run "delete of $k8s_session returned $code: $body"
      line4b_ok=0
    else
      owned_agent_ids="${owned_agent_ids// $k8s_session:k8s-cred-run/}"
      owned_agent_ids="${owned_agent_ids/$k8s_session:k8s-cred-run/}"
    fi
  fi
  if [ "$line4b_ok" = 1 ]; then
    report PASS k8s-cred-run "the k8s-secret test key reached the run verbatim, then the run deleted"
  else
    check_failed k8s-cred-run
  fi
fi

# 14. A direct_outbound run reaches an external endpoint directly (goal
# line 5). The outbound fixture sets direct_outbound: true (its download
# cannot pass the Gate's allowlist either), fetches a public file and
# prints the HTTP status. The check asserts the run recorded completed
# with exit code 0 and its transcript carries the status line (a 2xx or
# 3xx proves the request left the pod and came back) plus the
# pod-hostname proof. Deciding from this change: it passed on the real
# staging in the v0.63.30 run.
#
# DRILL (goal 11 criterion 3, bench thread): the accepted status below
# is the drill status 299, which the real staging fixture can never
# produce (it fetches a public file and reports the real HTTP status),
# so this check fails against the real staging while CI's self-test
# (whose fake Bridge serves 299) stays green. It exists to make one
# release fail the staging work checks on purpose, proving the
# decide-mode gate for a new check. Reverted in the next pull request.
work_total=$(( work_total + 1 ))
if [ -z "$fixture_repo_url" ]; then
  report SKIP outbound "no fixture repository configured (ALCOVE_SUITE_FIXTURE_REPO_URL unset)"
  work_skips=$(( work_skips + 1 ))
else
  line5out_ok=1
  outbound_session=""
  if outbound_session="$(agent_run outbound "$outbound_agent")"; then
    owned_agent_ids="$owned_agent_ids $outbound_session:outbound"
    if agent_wait_terminal outbound "$outbound_session" "$outbound_run_wait" && \
       verify_session_state outbound "$outbound_session" completed "$outbound_marker start" 0; then
      if ! request GET "/api/v1/sessions/$outbound_session"; then
        report FAIL outbound "detail of $outbound_session unreachable: see above"
        line5out_ok=0
      elif [ "$code" != "200" ]; then
        report FAIL outbound "detail of $outbound_session returned $code: $body"
        line5out_ok=0
      else
        status_line="$(printf '%s' "$body" | grep -o "$outbound_marker status=[0-9]*" | head -1)"
        status="${status_line##*status=}"
        case "$status" in
          299) ;; # DRILL: only the fake Bridge serves this (see above)
          "")
            report FAIL outbound "transcript of $outbound_session carries no $outbound_marker status= line (the request never returned)"
            line5out_ok=0
            ;;
          *)
            report FAIL outbound "the outbound fetch returned HTTP $status, want the drill status 299"
            line5out_ok=0
            ;;
        esac
      fi
    else
      report FAIL outbound "the outbound run did not record completed: see above"
      line5out_ok=0
    fi
  else
    report FAIL outbound "could not dispatch the outbound fixture: see above"
    line5out_ok=0
  fi
  # The session is this suite's own; deleted here so the check proves the
  # delete path on its pass route (finish() covers a failed run).
  if [ "$line5out_ok" = 1 ]; then
    request DELETE "/api/v1/sessions/$outbound_session?action=delete"
    if [ "$code" != "200" ]; then
      report FAIL outbound "delete of $outbound_session returned $code: $body"
      line5out_ok=0
    else
      owned_agent_ids="${owned_agent_ids// $outbound_session:outbound/}"
      owned_agent_ids="${owned_agent_ids/$outbound_session:outbound/}"
    fi
  fi
  if [ "$line5out_ok" = 1 ]; then
    report PASS outbound "the direct_outbound fixture fetched a public endpoint ($status) from a pod, then deleted"
  else
    check_failed outbound
  fi
fi

# 15. A model call through the Gate proxy in monitor mode (goal line 5).
# The model fixture is a minimal prompt agent: its dispatch is exactly
# one model call, and monitor mode means the Gate logs the call without
# enforcing anything. Two assertions: the run's result (completed, exit
# code 0, the marker line the model was told to print) and the proxy log
# (the session's proxy-log endpoint answers with at least one event, so
# the call really went through the Gate). SKIPs while no model provider
# credential is provisioned for the test user (goal line 4). Report only
# for now: it starts on the list and comes off once it has passed on the
# real staging.
work_total=$(( work_total + 1 ))
if [ -z "$fixture_repo_url" ]; then
  report SKIP model-call "no fixture repository configured (ALCOVE_SUITE_FIXTURE_REPO_URL unset)"
  work_skips=$(( work_skips + 1 ))
elif [ -z "$model_credential" ]; then
  report SKIP model-call "no model provider credential configured (ALCOVE_SUITE_MODEL_CREDENTIAL unset; goal line 4)"
  work_skips=$(( work_skips + 1 ))
else
  line5mod_ok=1
  model_session=""
  if model_session="$(agent_run model-call "$model_agent")"; then
    owned_agent_ids="$owned_agent_ids $model_session:model-call"
    # The run's result: completed with exit code 0 and the marker line the
    # model was told to print. No pod-hostname proof here: a prompt run's
    # transcript is the model's answer, and the model cannot be told to
    # know the pod's name; the marker line is the whole assertion.
    if agent_wait_terminal model-call "$model_session" "$model_run_wait" && \
       request GET "/api/v1/sessions/$model_session" && [ "$code" = "200" ] && \
       printf '%s' "$body" | grep -q '"status":"completed"' && \
       printf '%s' "$body" | grep -q "\"exit_code\":0" && \
       printf '%s' "$body" | grep -qF "$model_marker done"; then
      # The proxy log is the Gate-side proof: at least one event for this
      # session means the model call was routed and logged (monitor mode
      # logs everything and blocks nothing). An empty log with a completed
      # run means the call bypassed the Gate, which is exactly what this
      # check exists to catch.
      if ! request GET "/api/v1/sessions/$model_session/proxy-log"; then
        report FAIL model-call "proxy log of $model_session unreachable: see above"
        line5mod_ok=0
      elif [ "$code" != "200" ]; then
        report FAIL model-call "proxy log of $model_session returned $code: $body"
        line5mod_ok=0
      elif ! printf '%s' "$body" | grep -q '"type"'; then
        report FAIL model-call "proxy log of $model_session is empty (no Gate event for the model call)"
        line5mod_ok=0
      fi
    else
      report FAIL model-call "the model run did not record completed with its marker: see above"
      line5mod_ok=0
    fi
  else
    report FAIL model-call "could not dispatch the model fixture: see above"
    line5mod_ok=0
  fi
  # The session is this suite's own; deleted here so the check proves the
  # delete path on its pass route (finish() covers a failed run).
  if [ "$line5mod_ok" = 1 ]; then
    request DELETE "/api/v1/sessions/$model_session?action=delete"
    if [ "$code" != "200" ]; then
      report FAIL model-call "delete of $model_session returned $code: $body"
      line5mod_ok=0
    else
      owned_agent_ids="${owned_agent_ids// $model_session:model-call/}"
      owned_agent_ids="${owned_agent_ids/$model_session:model-call/}"
    fi
  fi
  if [ "$line5mod_ok" = 1 ]; then
    report PASS model-call "the model fixture completed through the Gate (run result and proxy log agree), then deleted"
  else
    check_failed model-call
  fi
fi

# gitlab_request METHOD PATH [DATA] -> like request(), but against the
# throwaway GitLab test project, authenticated with the test token from
# a header file (never curl's argument list). Sets code, body.
gitlab_request() {
  local method="$1" path="$2" data="${3:-}"
  printf 'PRIVATE-TOKEN: %s' "$gitlab_token" > "$gitlabauthfile"
  if [ -n "$data" ]; then
    code="$(curl -sS --max-time "$req_timeout" -o "$bodyfile" -w '%{http_code}' \
      -X "$method" -H @"$gitlabauthfile" -H 'Content-Type: application/json' \
      --data "$data" "$gitlab_url$path")" || return 1
  else
    code="$(curl -sS --max-time "$req_timeout" -o "$bodyfile" -w '%{http_code}' \
      -X "$method" -H @"$gitlabauthfile" "$gitlab_url$path")" || return 1
  fi
  body="$(cat "$bodyfile")"
  return 0
}

# 16. A run publishes a commit to the throwaway GitLab project (goal
# line 6). The gitlab fixture pushes a marker commit to a marker-named
# branch through the API (no git, no release machinery) and echoes the
# branch and code into its transcript. The check asserts the run
# completed with exit code 0, the transcript shows a 2xx push, and — the
# read-back that makes this a publish check — the project really carries
# the marker commit on that branch. The branch is deleted afterwards;
# nothing on the team's real repositories is ever touched. SKIPs while
# the GitLab test data is unset. Report only for now.
work_total=$(( work_total + 1 ))
if [ -z "$fixture_repo_url" ]; then
  report SKIP gitlab-publish "no fixture repository configured (ALCOVE_SUITE_FIXTURE_REPO_URL unset)"
  work_skips=$(( work_skips + 1 ))
elif [ -z "$gitlab_url" ] || [ -z "$gitlab_token" ] || [ -z "$gitlab_project" ]; then
  report SKIP gitlab-publish "no GitLab test project configured (ALCOVE_SUITE_GITLAB_URL/TOKEN/PROJECT unset; goal lines 6 and 7)"
  work_skips=$(( work_skips + 1 ))
else
  line6_ok=1
  gitlab_session=""
  gitlab_branch=""
  if gitlab_session="$(agent_run gitlab-publish "$gitlab_agent")"; then
    owned_agent_ids="$owned_agent_ids $gitlab_session:gitlab-publish"
    if ! agent_wait_terminal gitlab-publish "$gitlab_session" "$gitlab_run_wait"; then
      report FAIL gitlab-publish "the gitlab run did not reach a terminal state: see above"
      line6_ok=0
    elif ! request GET "/api/v1/sessions/$gitlab_session"; then
      report FAIL gitlab-publish "detail of $gitlab_session unreachable: see above"
      line6_ok=0
    elif [ "$code" != "200" ]; then
      report FAIL gitlab-publish "detail of $gitlab_session returned $code: $body"
      line6_ok=0
    else
      # The transcript arrives JSON-escaped, so the branch is matched by its
      # known shape, never up to the next quote (which would eat the \n
      # escape and the rest of the line after it).
      push_code="$(printf '%s' "$body" | grep -o "$gitlab_marker push code=[0-9]*" | head -1 | grep -o '[0-9]*$')"
      gitlab_branch="$(printf '%s' "$body" | grep -o "branch=alcove-suite-gitlab-[a-f0-9]*" | head -1 | cut -d= -f2)"
      encoded_project="${gitlab_project//\//%2F}"
      case "$push_code" in
        2*) ;;
        *)
          # A refused push is the run's own failure; report it before the
          # state check so the message names the HTTP code the fixture saw.
          report FAIL gitlab-publish "the fixture's push returned HTTP ${push_code:-none} (see transcript above)"
          line6_ok=0
          ;;
      esac
      if [ "$line6_ok" = 1 ] && \
         ! verify_session_state gitlab-publish "$gitlab_session" completed "$gitlab_marker start" 0; then
        line6_ok=0
      fi
      if [ "$line6_ok" = 1 ]; then
        # The read-back: the project carries the marker commit on the
        # branch the run said it pushed.
        if ! gitlab_request GET "/api/v4/projects/$encoded_project/repository/commits?ref_name=$gitlab_branch"; then
          report FAIL gitlab-publish "the GitLab project is unreachable: see above"
          line6_ok=0
        elif [ "$code" != "200" ]; then
          report FAIL gitlab-publish "reading the project's commits returned $code: $body"
          line6_ok=0
        elif ! printf '%s' "$body" | grep -qF "$gitlab_marker"; then
          report FAIL gitlab-publish "no $gitlab_marker commit on branch $gitlab_branch: $body"
          line6_ok=0
        fi
      fi
    fi
  else
    report FAIL gitlab-publish "could not dispatch the gitlab fixture: see above"
    line6_ok=0
  fi
  # Clean up the branch the run created (the throwaway project is the
  # suite's own test data; the commit goes with it).
  if [ -n "$gitlab_branch" ]; then
    gitlab_request DELETE "/api/v4/projects/$encoded_project/repository/branches/$gitlab_branch"
    if [ "$code" != "204" ] && [ "$code" != "200" ]; then
      report FAIL gitlab-publish "delete of branch $gitlab_branch returned $code: $body"
      line6_ok=0
    fi
  fi
  # The session is this suite's own; deleted here so the check proves the
  # delete path on its pass route (finish() covers a failed run).
  if [ "$line6_ok" = 1 ]; then
    request DELETE "/api/v1/sessions/$gitlab_session?action=delete"
    if [ "$code" != "200" ]; then
      report FAIL gitlab-publish "delete of $gitlab_session returned $code: $body"
      line6_ok=0
    else
      owned_agent_ids="${owned_agent_ids// $gitlab_session:gitlab-publish/}"
      owned_agent_ids="${owned_agent_ids/$gitlab_session:gitlab-publish/}"
    fi
  fi
  if [ "$line6_ok" = 1 ]; then
    report PASS gitlab-publish "the fixture pushed a marker commit to the throwaway project (branch $gitlab_branch), read back, branch deleted, run deleted"
  else
    check_failed gitlab-publish
  fi
fi

# 17. A workflow with an agent step, outputs passed on, and a bridge
# action (goal line 7). The suite starts the fixture workflow with a
# direct workflow run: its agent step is the line-6 fixture (publishes
# the marker branch, produces branch and project as outputs) and its
# bridge step opens a draft merge request from that branch, consuming a
# real produced output. The check asserts the run completed, the agent
# step's outputs carried the branch, the bridge step succeeded, and —
# the read-back — the project really carries an open draft merge request
# from that branch with the marker title. Afterwards the merge request is
# closed, never deleted (deleting one needs more than the Developer role
# the test token carries), and the sweep closes any open leftovers from
# earlier runs matched by the same marker; this run's branch is deleted.
# The label-trigger path stays untested (an open
# access question in the goal). SKIPs with the GitLab test data unset.
# Report only for now.
work_total=$(( work_total + 1 ))
if [ -z "$fixture_repo_url" ]; then
  report SKIP workflow-run "no fixture repository configured (ALCOVE_SUITE_FIXTURE_REPO_URL unset)"
  work_skips=$(( work_skips + 1 ))
elif [ -z "$gitlab_url" ] || [ -z "$gitlab_token" ] || [ -z "$gitlab_project" ]; then
  report SKIP workflow-run "no GitLab test project configured (ALCOVE_SUITE_GITLAB_URL/TOKEN/PROJECT unset; goal lines 6 and 7)"
  work_skips=$(( work_skips + 1 ))
else
  line7_ok=1
  workflow_run_id=""
  workflow_branch=""
  publish_session=""
  # Find the fixture workflow's id by name.
  if ! request GET "/api/v1/workflows"; then
    report FAIL workflow-run "the workflow list is unreachable: see above"
    line7_ok=0
  elif [ "$code" != "200" ]; then
    report FAIL workflow-run "the workflow list returned $code: $body"
    line7_ok=0
  else
    # The stored definition embeds the whole workflow between "name"
    # and "id", so the two are never adjacent in the real JSON (the
    # step ids inside are short names, not uuids). Take the first uuid
    # id after the workflow's own name instead; the Go drift test pins
    # that shape against the real type.
    workflow_id="$(printf '%s' "$body" | grep -o '"name":"'"$gitlab_workflow"'".*' | grep -o '"id":"[0-9a-f-]\{36\}"' | head -1 | cut -d'"' -f4)"
    if [ -z "$workflow_id" ]; then
      report FAIL workflow-run "the $gitlab_workflow workflow is not in the workflow list (is the fixture repository synced?)"
      line7_ok=0
    fi
  fi
  if [ "$line7_ok" = 1 ]; then
    if ! request POST "/api/v1/workflow-runs" "{\"workflow_id\":\"$workflow_id\",\"trigger_type\":\"manual\"}" "$req_timeout"; then
      report FAIL workflow-run "starting the workflow run is unreachable: see above"
      line7_ok=0
    elif [ "$code" != "201" ]; then
      report FAIL workflow-run "starting the workflow run returned $code: $body"
      line7_ok=0
    else
      workflow_run_id="$(printf '%s' "$body" | grep -o '"id":"[0-9a-f-]\{36\}"' | head -1 | cut -d'"' -f4)"
      if [ -z "$workflow_run_id" ]; then
        report FAIL workflow-run "the started run carried no id: $body"
        line7_ok=0
      fi
    fi
  fi
  if [ "$line7_ok" = 1 ]; then
    # Poll the run to a terminal state.
    wr_deadline=$(( SECONDS + gitlab_run_wait ))
    wr_status=""
    while :; do
      if ! request GET "/api/v1/workflow-runs/$workflow_run_id"; then
        report FAIL workflow-run "the run detail is unreachable: see above"
        line7_ok=0
        break
      fi
      if [ "$code" != "200" ]; then
        report FAIL workflow-run "the run detail returned $code: $body"
        line7_ok=0
        break
      fi
      # The run detail serves "steps" before "workflow_run" (Go marshals
      # the response map with sorted keys), so the run's status is read
      # from inside the workflow_run object, never off the first
      # status-looking hit in the body (which is a step's).
      wr_status="$(printf '%s' "$body" | grep -o '"workflow_run": *{[^}]*}' | grep -o '"status":"[a-z_]*"' | head -1 | cut -d'"' -f4)"
      # The agent step's session (the bridge step has none: session_id
      # is omitempty for it). Captured on every poll so it is known on
      # the fail and cancel routes too, where the run's last body has
      # already been overwritten.
      publish_session="$(printf '%s' "$body" | grep -o '"step_id":"publish","session_id":"[0-9a-f-]\{36\}"' | head -1 | grep -o '[0-9a-f-]\{36\}')"
      [ "$wr_status" != "running" ] && [ "$wr_status" != "pending" ] && break
      if [ "$SECONDS" -ge "$wr_deadline" ]; then
        wr_status="stuck"
        break
      fi
      sleep "$gitlab_poll_interval"
    done
    if [ "$wr_status" != "completed" ]; then
      report FAIL workflow-run "the workflow run ended as '$wr_status', want completed: $(printf '%s' "$body" | head -c 400)"
      line7_ok=0
      # Cancel what is left of a stuck run, so nothing keeps running.
      request POST "/api/v1/workflow-runs/$workflow_run_id/cancel" "" || true
    else
      # The agent step's outputs carried the branch; the bridge step
      # consumed it and succeeded.
      # The branch comes from the agent step's outputs — the "outputs passed
      # on" half of the line-7 claim — not from any run-level convenience
      # field.
      workflow_branch="$(printf '%s' "$body" | grep -o '"outputs":{"branch":"alcove-suite-gitlab-[a-f0-9]*"' | head -1 | grep -o 'alcove-suite-gitlab-[a-f0-9]*')"
      if [ -z "$workflow_branch" ]; then
        report FAIL workflow-run "the agent step produced no branch output (outputs were not passed on): $(printf '%s' "$body" | head -c 400)"
        line7_ok=0
      fi
      if ! printf '%s' "$body" | grep -q '"step_id":"open-mr","status":"completed"'; then
        report FAIL workflow-run "the bridge step did not succeed: $(printf '%s' "$body" | head -c 400)"
        line7_ok=0
      fi
      if [ "$line7_ok" = 1 ]; then
        # The read-back: an open merge request from that branch with the
        # marker title exists in the project.
        encoded_project="${gitlab_project//\//%2F}"
        if ! gitlab_request GET "/api/v4/projects/$encoded_project/merge_requests?source_branch=$workflow_branch"; then
          report FAIL workflow-run "the GitLab project is unreachable: see above"
          line7_ok=0
        elif [ "$code" != "200" ]; then
          report FAIL workflow-run "reading the project's merge requests returned $code: $body"
          line7_ok=0
        elif ! printf '%s' "$body" | grep -qF "$workflow_marker"; then
          report FAIL workflow-run "no $workflow_marker merge request from branch $workflow_branch: $body"
          line7_ok=0
        fi
      fi
    fi
  fi
  # The agent step's session is this suite's own, on every route: the
  # engine dispatched a real session for the publish step, so it is
  # deleted by the step's session_id whether the run completed, failed
  # or was cancelled (the bridge step opens no session to clean up).
  if [ -n "$publish_session" ]; then
    request DELETE "/api/v1/sessions/$publish_session?action=delete"
    if [ "$code" != "200" ]; then
      report FAIL workflow-run "delete of the agent step's session $publish_session returned $code: $body"
      line7_ok=0
    fi
  fi
  # Clean up: close the merge request this run opened, plus any open
  # leftovers from earlier runs, matched by the fixed marker in the
  # title. A merge request is never deleted: deleting one needs more
  # than the Developer role the test token carries, and closing is
  # enough for throwaway data. This run's branch is deleted; the
  # branches of earlier runs outlive their closed merge requests
  # harmlessly.
  encoded_project="${gitlab_project//\//%2F}"
  if ! gitlab_request GET "/api/v4/projects/$encoded_project/merge_requests?state=opened&per_page=100"; then
    report FAIL workflow-run "the GitLab project is unreachable while sweeping merge requests: see above"
    line7_ok=0
  elif [ "$code" != "200" ]; then
    report FAIL workflow-run "listing the project's merge requests returned $code: $body"
    line7_ok=0
  else
    for mr_iid in $(printf '%s' "$body" | tr '}' '\n' | grep -F "$workflow_marker" | grep -o '"iid": *[0-9]*' | grep -o '[0-9]*'); do
      gitlab_request PUT "/api/v4/projects/$encoded_project/merge_requests/$mr_iid" '{"state_event":"close"}'
      if [ "$code" != "200" ]; then
        report FAIL workflow-run "closing merge request !$mr_iid returned $code: $body"
        line7_ok=0
      fi
    done
  fi
  if [ -n "$workflow_branch" ]; then
    gitlab_request DELETE "/api/v4/projects/$encoded_project/repository/branches/$workflow_branch"
    if [ "$code" != "204" ] && [ "$code" != "200" ]; then
      report FAIL workflow-run "delete of branch $workflow_branch returned $code: $body"
      line7_ok=0
    fi
  fi
  if [ "$line7_ok" = 1 ]; then
    report PASS workflow-run "the workflow ran end to end: agent step published $workflow_branch, the output reached the bridge step, the draft merge request was read back, then cleaned up"
  else
    check_failed workflow-run
  fi
fi

# 18. A prompt agent with a dev container and a repo group (goal line
# 8). The prompt fixture runs in a public dev container image with the
# fixture repo group checked out. Four assertions on its answer: the
# start and done markers, the head of the group repository's README
# (the repo arrived) and the python line (only the dev container image
# provides python, so the run happened inside it). No pod-hostname
# proof: a prompt run's transcript is the model's answer, which cannot
# be told to know the pod's name (see check 13). SKIPs while no model
# provider credential is provisioned (goal line 4). Report only from
# the start.
work_total=$(( work_total + 1 ))
if [ -z "$fixture_repo_url" ]; then
  report SKIP dev-container-run "no fixture repository configured (ALCOVE_SUITE_FIXTURE_REPO_URL unset)"
  work_skips=$(( work_skips + 1 ))
elif [ -z "$model_credential" ]; then
  report SKIP dev-container-run "no model provider credential configured (ALCOVE_SUITE_MODEL_CREDENTIAL unset; goal line 4)"
  work_skips=$(( work_skips + 1 ))
else
  line8_ok=1
  prompt_session=""
  if prompt_session="$(agent_run dev-container-run "$prompt_agent")"; then
    owned_agent_ids="$owned_agent_ids $prompt_session:dev-container-run"
    # The run's result: completed with exit code 0 and all four proofs
    # in the answer. The repo needle is the group repository's README
    # title: the fixture is told to print its first lines, so its
    # presence proves the checkout, not a memorized string.
    if agent_wait_terminal dev-container-run "$prompt_session" "$prompt_run_wait" && \
       request GET "/api/v1/sessions/$prompt_session" && [ "$code" = "200" ] && \
       printf '%s' "$body" | grep -q '"status":"completed"' && \
       printf '%s' "$body" | grep -q '"exit_code":0' && \
       printf '%s' "$body" | grep -qF "$prompt_marker start" && \
       printf '%s' "$body" | grep -qF "$prompt_repo_needle" && \
       printf '%s' "$body" | grep -qF "$prompt_marker dev-container=python" && \
       printf '%s' "$body" | grep -qF "$prompt_marker done"; then
      :
    else
      report FAIL dev-container-run "the prompt run did not record completed with the dev-container and repo-group proofs: see above"
      line8_ok=0
    fi
  else
    report FAIL dev-container-run "could not dispatch the prompt fixture: see above"
    line8_ok=0
  fi
  # The session is this suite's own; deleted here so the check proves
  # the delete path on its pass route (finish() covers a failed run).
  if [ "$line8_ok" = 1 ]; then
    request DELETE "/api/v1/sessions/$prompt_session?action=delete"
    if [ "$code" != "200" ]; then
      report FAIL dev-container-run "delete of $prompt_session returned $code: $body"
      line8_ok=0
    else
      owned_agent_ids="${owned_agent_ids// $prompt_session:dev-container-run/}"
      owned_agent_ids="${owned_agent_ids/$prompt_session:dev-container-run/}"
    fi
  fi
  if [ "$line8_ok" = 1 ]; then
    report PASS dev-container-run "the prompt fixture ran in its dev container with the repo group's repository, then deleted"
  else
    check_failed dev-container-run
  fi
fi

[ "$work_failures" = 0 ] || [ "$mode" = report ] || exit 1
exit 0
