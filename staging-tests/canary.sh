#!/usr/bin/env bash
# The production canary (goal 11 criterion 8, staging-tests/canary.md).
#
# The promoter's suite runner invokes this instead of run.sh right after a
# production release goes live: same runner, same clone at the release tag,
# ALCOVE_TARGET_URL pointing at the production install, ALCOVE_EXPECTED_VERSION
# the released version, and the canary test login in the same
# ALCOVE_STAGING_TEST_USERNAME/PASSWORD variables (the runner is target
# agnostic). There is no report-only mode here: the canary decides, so a
# failed check holds the next release through the promoter's existing
# hold machinery.
#
# The two checks are the staging suite's gitlab-publish and workflow-run
# bodies, sourced from lib/gitlab.sh so the two callers share one
# implementation; the staging suite keeps its SKIP gates and report-only
# list, the canary runs with an empty report-only list (every check that
# runs decides) and SKIPs only while its settings are unset — a SKIP is
# never a hold, so the promoter image can merge and restart before the
# test user and the GitLab keys exist.
#
# Contract:
#   ALCOVE_TARGET_URL              install base URL (no trailing slash)
#   ALCOVE_EXPECTED_VERSION        version without the v
#   ALCOVE_STAGING_TEST_USERNAME   the canary's plain test user (optional)
#   ALCOVE_STAGING_TEST_PASSWORD   its password (optional)
#   ALCOVE_SUITE_FIXTURE_REPO_URL  the canary fixture repo (optional)
#   ALCOVE_SUITE_GITLAB_URL/TOKEN/PROJECT  the throwaway test project
# Exit 0 = pass, 1 = fail. Only bash, curl and coreutils, like run.sh.
# Masking, per-step deadlines and cleanup follow run.sh: every printed
# line goes through mask(), the password and the GitLab token never sit
# in curl's argument list, and a failed run cleans up its own leftovers.

set -uo pipefail

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

[ -n "${ALCOVE_TARGET_URL:-}" ] || fail "ALCOVE_TARGET_URL not set"
[ -n "${ALCOVE_EXPECTED_VERSION:-}" ] || fail "ALCOVE_EXPECTED_VERSION not set"

base="${ALCOVE_TARGET_URL%/}"
# The canary always decides: there is no report mode and no report-only
# list, so is_report_only never matches and check_failed is always a
# deciding failure.
mode="decide"
report_only=""

user="${ALCOVE_STAGING_TEST_USERNAME:-}"
pass="${ALCOVE_STAGING_TEST_PASSWORD:-}"

# Per-step deadlines, in seconds. Overridable so the tests can shrink them.
login_timeout="${ALCOVE_SUITE_LOGIN_TIMEOUT:-30}"
req_timeout="${ALCOVE_SUITE_REQUEST_TIMEOUT:-30}"
poll_interval="${ALCOVE_SUITE_POLL_INTERVAL:-5}"

# The same settings and markers the staging suite uses for its GitLab
# checks, so the shared bodies in lib/gitlab.sh run unchanged. The
# fixture names and markers must never drift from the canary fixture set
# (fixtures/canary), which the byte-identical pin test holds to the
# staging set.
fixture_repo_url="${ALCOVE_SUITE_FIXTURE_REPO_URL:-}"
gitlab_agent="alcove-suite-gitlab-fixture"     # pushes the marker commit
gitlab_workflow="alcove-suite-workflow-fixture" # the fixture workflow's name
gitlab_marker="ALCOVE-SUITE-GITLAB-FIXTURE"    # the fixture prints/commits this
workflow_marker="ALCOVE-SUITE-WORKFLOW-FIXTURE" # the draft MR title carries this
gitlab_url="${ALCOVE_SUITE_GITLAB_URL:-}"
gitlab_token="${ALCOVE_SUITE_GITLAB_TOKEN:-}"
gitlab_project="${ALCOVE_SUITE_GITLAB_PROJECT:-}"
gitlab_run_wait="${ALCOVE_SUITE_GITLAB_RUN_WAIT:-600}"
gitlab_poll_interval="${ALCOVE_SUITE_GITLAB_POLL_INTERVAL:-$poll_interval}"
# The marker prefix the fixtures put in every branch they push; the
# leftover sweep below matches it.
branch_prefix="alcove-suite-gitlab-"

# --- masking (as in run.sh: plain, escaped and twice-escaped forms) --------
escaped_pass=""
escaped_pass2=""
json_escape() {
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
  if [ -n "${gitlab_token:-}" ]; then
    s="${s//"$gitlab_token"/**REDACTED**}"
  fi
  printf '%s' "$s"
}

report() { # state check detail
  echo "REPORT: $1 $2: $(mask "$3")"
}

is_report_only() { return 1; } # the canary has no report-only list

work_total=0
work_failures=0
work_skips=0
owned_agent_ids=""

note_work_result() { # exit-code-of-check check-name
  if [ "$1" != 0 ]; then
    work_failures=$(( work_failures + 1 ))
  fi
}

# check_failed CHECK -> the canary decides every check it runs, so a
# failed check always ends the run with exit 1; the finish trap still
# cleans up whatever the failed check left behind.
check_failed() {
  work_failures=$(( work_failures + 1 ))
  work_exit
}

work_exit() {
  exit 1
}

# --- request plumbing (as in run.sh: bodies and auth headers through files)
token=""
bodyfile="$(mktemp)"
datafile="$(mktemp)"
authfile="$(mktemp)"
gitlabauthfile="$(mktemp)"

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

# agent_run TAG NAME -> echoes the dispatched session's id. The same
# dispatch path run.sh uses (the agent-definitions run endpoint).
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

# fail_detail ID OWNER -> prints what a failed run recorded, masked, so
# the promoter log alone answers why a run went wrong. Same shape as
# run.sh's.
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

# finish() -> cleanup on every exit path: the canary's own runs are
# deleted (with the fail detail printed first), the token is discarded,
# and the summary line the promoter greps is last. A cleanup failure
# fails the run: throwaway data must not outlive a failed canary.
finish() {
  local rc=$?
  if [ -n "$token" ]; then
    local entry id owner st cleanup_failed=0
    for entry in $owned_agent_ids; do
      id="${entry%%:*}"; owner="${entry##*:}"
      request GET "/api/v1/sessions/$id" || { cleanup_failed=1; continue; }
      st="$(printf '%s' "$body" | grep -o '"status":"[a-z]*"' | head -1 | cut -d'"' -f4)"
      if [ -n "$st" ] && [ "$st" != "completed" ]; then
        fail_detail "$id" "$owner"
      fi
      if [ "$st" = "running" ]; then
        request DELETE "/api/v1/sessions/$id" || true
      fi
      request DELETE "/api/v1/sessions/$id?action=delete" || true
      [ "$code" = "200" ] || cleanup_failed=1
    done
    if [ "$cleanup_failed" = "1" ]; then
      report FAIL cleanup "a canary run was not removed (see log above)"
      rc=1
    fi
    token=""
  fi
  rm -f "$bodyfile" "$datafile" "$authfile" "$gitlabauthfile"
  echo "REPORT: canary checks: $(( ${work_total:-0} - work_failures - work_skips )) passed, $work_failures failed, $work_skips skipped"
  exit "$rc"
}
trap finish EXIT

# --- deciding check: health + exact version (as in run.sh) -----------------

url="$base/api/v1/health"
code="$(curl -sS --max-time 30 -o "$bodyfile" -w '%{http_code}' "$url")" \
  || fail "health endpoint unreachable: $url"
body="$(cat "$bodyfile")"
[ "$code" = "200" ] || fail "health status $code, want 200: $body"
echo "$body" | grep -q '"status":"healthy"' || fail "install not healthy: $body"
echo "$body" | grep -q '"db":true' || fail "database not up: $body"
echo "$body" | grep -q "\"version\":\"$ALCOVE_EXPECTED_VERSION\"" \
  || fail "wrong version: $body (want $ALCOVE_EXPECTED_VERSION)"
echo "PASS: healthy on $ALCOVE_EXPECTED_VERSION"

# --- sign in, or SKIP visibly (an unset canary login holds nothing) --------

if [ -z "$user" ] || [ -z "$pass" ]; then
  # canary_required (the promoter's public setting): once the canary is
  # set up, a missing login is a failure, never a silent SKIP that makes
  # every release look fine.
  if [ -n "${ALCOVE_CANARY_REQUIRED:-}" ]; then
    report FAIL canary "no canary test login configured (ALCOVE_STAGING_TEST_USERNAME/PASSWORD unset); canary_required is on"
    work_total=1
    work_failures=1
    work_exit
  fi
  report SKIP canary "no canary test login configured (ALCOVE_STAGING_TEST_USERNAME/PASSWORD unset); only health and version ran"
  work_skips=1
  work_total=1
  exit 0
fi

work_total=$(( work_total + 1 ))
request POST /api/v1/auth/login \
  "$(printf '{"username":"%s","password":"%s"}' "$(json_escape "$user")" "$(json_escape "$pass")")" \
  "$login_timeout"
if [ "$code" != "200" ]; then
  report FAIL canary-sign-in "login returned $code: $body"
  note_work_result 1 canary-sign-in
  work_exit
fi
token="$(printf '%s' "$body" | grep -o '"token":"[^"]*"' | head -1 | cut -d'"' -f4)"
if [ -z "$token" ]; then
  report FAIL canary-sign-in "login response carried no token: $body"
  note_work_result 1 canary-sign-in
  work_exit
fi
report PASS canary-sign-in "login as $user accepted"

# --- leftover sweep: earlier runs' branches and merge requests --------------
#
# The throwaway project is the canary's own test data, so anything the
# fixed markers own is a leftover: marker branches are deleted (a
# cut-off run never cleans its own), open marker merge requests are
# closed, never deleted (deleting one needs more than the Developer role
# the test token carries). The checks' own cleanup still runs afterwards;
# the sweep is only the safety net for runs that never finished.
. "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/lib/gitlab.sh"
if [ -n "$gitlab_url" ] && [ -n "$gitlab_token" ] && [ -n "$gitlab_project" ]; then
  encoded_project="${gitlab_project//\//%2F}"
  # Branches: delete every branch carrying the marker prefix.
  if gitlab_request GET "/api/v4/projects/$encoded_project/repository/branches?per_page=100"; then
    if [ "$code" = "200" ]; then
      for b in $(printf '%s' "$body" | grep -o "\"name\":\"$branch_prefix[^\"]*\"" | cut -d'"' -f4); do
        gitlab_request DELETE "/api/v4/projects/$encoded_project/repository/branches/$b"
        if [ "$code" != "204" ] && [ "$code" != "200" ]; then
          report FAIL canary-sweep "delete of leftover branch $b returned $code: $body"
          work_failures=$(( work_failures + 1 ))
        fi
      done
    else
      report FAIL canary-sweep "branch listing returned $code: $body"
      work_failures=$(( work_failures + 1 ))
    fi
  else
    report FAIL canary-sweep "branch listing unreachable: see above"
    work_failures=$(( work_failures + 1 ))
  fi
  # Merge requests: close every open MR whose title carries the marker.
  if gitlab_request GET "/api/v4/projects/$encoded_project/merge_requests?state=opened&per_page=100"; then
    if [ "$code" = "200" ]; then
      for mr_iid in $(printf '%s' "$body" | tr '}' '\n' | grep -F "$workflow_marker" | grep -o '"iid": *[0-9]*' | grep -o '[0-9]*'); do
        gitlab_request PUT "/api/v4/projects/$encoded_project/merge_requests/$mr_iid" '{"state_event":"close"}'
        if [ "$code" != "200" ]; then
          report FAIL canary-sweep "closing leftover merge request !$mr_iid returned $code: $body"
          work_failures=$(( work_failures + 1 ))
        fi
      done
    else
      report FAIL canary-sweep "merge request listing returned $code: $body"
      work_failures=$(( work_failures + 1 ))
    fi
  else
    report FAIL canary-sweep "merge request listing unreachable: see above"
    work_failures=$(( work_failures + 1 ))
  fi
fi

# --- the two checks (shared bodies, lib/gitlab.sh) --------------------------
#
# The SKIP gates inside the shared bodies stay: while the canary settings
# are unset the checks SKIP with a visible line and the release is not
# held, so the promoter can go live before the test user exists.
check_gitlab_publish

check_workflow_run

# Every failure counted anywhere in the run decides the exit: a failed
# sweep must not be waved through by a passing check after it.
if [ "$work_failures" -gt 0 ]; then
  work_exit
fi
exit 0
