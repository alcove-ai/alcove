# The GitLab checks shared by the staging suite (run.sh) and the
# production canary (canary.sh): gitlab_request plus the gitlab-publish
# and workflow-run check bodies, factored out of run.sh verbatim so the
# two callers cannot drift apart. The staging suite keeps its SKIP
# behavior (settings unset -> SKIP, report_only list -> report only);
# the canary decides every check that runs, by setting report_only empty
# and mode to decide before it sources this file.
#
# Contract with the sourcing script, all defined by the caller before
# this file is sourced and used only at call time:
#   gitlab_url gitlab_token gitlab_project      test project settings
#   gitlab_agent gitlab_workflow gitlab_marker workflow_marker
#   gitlab_run_wait gitlab_poll_interval        deadlines
#   fixture_repo_url                            fixture-repo gate
#   req_timeout poll_interval                   generic deadlines
#   bodyfile gitlabauthfile                     curl scratch files
#   work_total work_skips work_failures         check accounting
#   owned_agent_ids                             this run's own sessions
#   report check_failed request agent_run agent_wait_terminal
#   verify_session_state mask is_report_only
# (run.sh also provides report_only_fail; the canary never fails a
# report-only check because its list is empty.)

# skip_gate CHECK MESSAGE -> a missing setting SKIPs while the canary is
# being set up, and counts as a failure once the promoter's
# canary_required setting is on (ALCOVE_CANARY_REQUIRED set by its
# runner): a missing key must never make a set-up canary look green.
skip_gate() { # check-name message
  if [ -n "${ALCOVE_CANARY_REQUIRED:-}" ]; then
    report FAIL "$1" "$2"
    work_failures=$(( work_failures + 1 ))
  else
    report SKIP "$1" "$2"
    work_skips=$(( work_skips + 1 ))
  fi
}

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

check_gitlab_publish() {
# 16. A run publishes a commit to the throwaway GitLab project (goal
# line 6). The gitlab fixture pushes a marker commit to a marker-named
# branch through the API (no git, no release machinery) and echoes the
# branch and code into its transcript. The check asserts the run
# completed with exit code 0, the transcript shows a 2xx push, and — the
# read-back that makes this a publish check — the project really carries
# the marker commit on that branch. The branch is deleted afterwards;
# nothing on the team's real repositories is ever touched. SKIPs while
# the GitLab test data is unset; the staging suite keeps these
# report-only, the canary decides everything that runs.
work_total=$(( work_total + 1 ))
if [ -z "$fixture_repo_url" ]; then
  skip_gate gitlab-publish "no fixture repository configured (ALCOVE_SUITE_FIXTURE_REPO_URL unset)"
elif [ -z "$gitlab_url" ] || [ -z "$gitlab_token" ] || [ -z "$gitlab_project" ]; then
  skip_gate gitlab-publish "no GitLab test project configured (ALCOVE_SUITE_GITLAB_URL/TOKEN/PROJECT unset; goal lines 6 and 7)"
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
}

check_workflow_run() {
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
# access question in the goal). SKIPs with the GitLab test data unset;
# the staging suite keeps these report-only, the canary decides
# everything that runs.
work_total=$(( work_total + 1 ))
if [ -z "$fixture_repo_url" ]; then
  skip_gate workflow-run "no fixture repository configured (ALCOVE_SUITE_FIXTURE_REPO_URL unset)"
elif [ -z "$gitlab_url" ] || [ -z "$gitlab_token" ] || [ -z "$gitlab_project" ]; then
  skip_gate workflow-run "no GitLab test project configured (ALCOVE_SUITE_GITLAB_URL/TOKEN/PROJECT unset; goal lines 6 and 7)"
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
}

