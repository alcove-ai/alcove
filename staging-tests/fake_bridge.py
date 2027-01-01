#!/usr/bin/env python3
"""A fake Alcove Bridge for testing staging-tests/run.sh in CI.

It serves exactly the endpoints the suite uses, with scripted behavior chosen
by environment variables, so the tests can cover pass and every failure path:

  FAKE_HEALTH          health body served (default healthy on 9.9.9)
  FAKE_LOGIN_FAIL      "401" or "500" to fail login, "" to accept anything
  FAKE_CREDENTIALS     "user:pass" the login demands (default suite:s3cret)
  FAKE_SESSION_MODE    what the dispatched task does:
                         complete     finishes with the marker and pod hostname
                         wrong-marker finishes with a wrong marker
                         never        stays running forever
                         error        ends as error
                         wrong-host   finishes with a foreign hostname
  FAKE_COMPLETION_POLLS how many GET-detail calls answer "running" first
  FAKE_DELETE_FAIL     "500" to fail session deletes
  FAKE_AGENT_DELETE_FAIL non-empty to fail deletes of the agent-run
                       sessions only (the line-9 fixture runs), so a red
                       test can leave exactly those behind
  FAKE_LEFTOVERS       JSON list of pre-seeded leftover sessions
  FAKE_STATE_FILE      path: the fake appends one JSON line per event
                       (login-ok, created <id>, delete <id>, cancel <id>,
                       repos-put, bulk-delete) so the tests can assert what
                       the suite actually did.
  FAKE_FIXTURE_SLOT    the schedule fixture's slot length in seconds
                       (default 60; the suite is told the same number)
  FAKE_FIXTURE_RUN_HOLD  seconds a fixture run stays "running" after its
                       start before it completes (default 0). A real run is
                       in flight while its pod works; the hold lets the
                       tests exercise the suite's waiting.
  FAKE_SCHEDULE_MODE   what the fixture schedule does once attached:
                         once    (default) fire one run at the next slot boundary
                         double  like once, but two runs in the same slot
                         every   one run per slot boundary, from
                                 FAKE_EVERY_SPAN seconds before attach
                                 (default 60) through now
                                 (survival-check history)
                         never   never fire
  FAKE_SCHEDULE_HOLE_AT   epoch: that slot never fires (missed)
  FAKE_DOUBLE_AT          epoch: that slot fires twice (doubled)
  FAKE_STUCK_AT           epoch: that slot's run never finishes (stuck)
  FAKE_SCHEDULE_DELAY  seconds before the next slot boundary counts as the
                       fire time (default 1)
  FAKE_SCHEDULE_PHASE_MAX  the most seconds after a slot boundary a run may
                       land (default 60). A real scheduler never fires on
                       the boundary: the Bridge ticks every 60 s from
                       whenever it started, so a slot's run lands at a
                       phase into the slot that moves with every restart.
                       Capped at half the slot so a fired run always stays
                       inside its slot.
  FAKE_HIDE_SCHEDULE   non-empty to keep the schedule out of /api/v1/schedules
  FAKE_SEEDED_SCHEDULE_SESSIONS  JSON list of fixture runs the schedule
                       supposedly created before this run (id, task_id,
                       started_at), for the survival check. They obey
                       FAKE_FIXTURE_RUN_HOLD and FAKE_STUCK_AT like any
                       other fixture run. An optional "appears_at" epoch
                       keeps a seeded run out of every listing until that
                       time: its slot looks settled before the second run
                       turns up in it.

  The line-9 fixture dispatches (POST /api/v1/agent-definitions/NAME/run
  for the timeout and fail fixtures) create runs that finish on their own:
  the timeout run records "timeout" with its start-marker partial
  transcript, the fail run records "error" with exit code 7. Knobs to
  break what the checks guard:

  FAKE_TIMEOUT_RECORDS  status the timeout run records instead of
                        "timeout" (e.g. "error", "completed")
  FAKE_FAIL_RECORDS     status the fail run records instead of "error"
  FAKE_FAIL_EXIT        exit code the fail run records (default 7)
  FAKE_AGENT_RUN_POLLS  how many GET-detail calls answer "running"
                        first (default 1), like FAKE_COMPLETION_POLLS
  FAKE_HIDE_AGENT_DEFS non-empty to answer 404 to every fixture dispatch,
                        as if the fixture repository had never synced
  FAKE_EXEC_RECORDS    status the exec run records instead of
                        "completed"
  FAKE_EXEC_TRANSCRIPT "no-args" (the transcript carries the env line but
                        none of the arg lines) or "no-env" (args but no
                        env line) — to break what the exec check guards
  FAKE_EXEC_EXIT       exit code the exec run records (default 0), so the
                        check's exit-code assertion can be proven red
  FAKE_OUTBOUND_STATUS the HTTP status the outbound fixture's fetch
                      reports (default 200); anything but 2xx/3xx fails
                      the suite's check
FAKE_MODEL_RECORDS   status the model run records instead of "completed"
FAKE_MODEL_TRANSCRIPT "no-marker" (the model answer carries no marker
                      line), like FAKE_EXEC_TRANSCRIPT
FAKE_PROMPT_RECORDS  status the prompt fixture run records instead of
                      "completed"
FAKE_PROMPT_TRANSCRIPT what the prompt fixture's answer misses:
                      "no-repo" (no README line, the repo group never
                      reached the run), "no-os-release" (no os-release
                      lines, the run happened outside the dev container),
                      "no-marker" (no marker lines at all). The run's
                      prompt always carries the marker lines (like the
                      real Bridge's detail), so these modes prove the
                      checks read the transcript, never the prompt.
FAKE_PROXY_LOG       what the proxy-log endpoint answers for the model
                      call's run (the entries are the real
                      ProxyLogEntry shape, like the real Bridge): ""
                      (default, the model call's own entry: service llm,
                      decision allow, upstream_status_code 200), "late"
                      (the entry appears only after a few reads, like
                      the Gate's 5 s flush landing after the run
                      finished), "empty" (no entries at all: the call
                      bypassed the Gate), "unrelated" (only an entry the
                      model call did not make, which must not pass the
                      check), "no-upstream" (the model call's own entry
                      without upstream_status_code, the pre-goal-6 Gate
                      that logged only its own answer)
FAKE_REFUSAL_RECORDS status the refusal run records instead of "error"
FAKE_REFUSAL_LOG     what the proxy-log endpoint answers for the
                      refusal run: "" (default, the refused call's own
                      entry: service llm, decision allow,
                      status_code 404, upstream_status_code 404),
                      "no-upstream" (the same entry without
                      upstream_status_code, the pre-goal-6 Gate),
                      "empty" (no entries at all)
FAKE_GITLAB_URL      base URL of the fake GitLab (fake_gitlab.py) the
                      gitlab fixture run and the workflow simulation
                      publish to; without it both record the failure the
                      real run would
FAKE_GITLAB_TOKEN    the PRIVATE-TOKEN for those API calls
FAKE_GITLAB_PROJECT  the project path the commits and MRs go to
FAKE_GITLAB_MODE     "push-refused" to make the fixture run's push fail
                      (the run records error with exit code 9, like the
                      real executable on a non-2xx)
FAKE_WORKFLOW_MODE   what the workflow simulation does: "" (default, the
                      full publish + open-mr pass), "no-mr" (the bridge
                      action fails: the run completes without the MR),
                      "no-output" (the agent step produces no outputs,
                      so the bridge step gets empty inputs)
FAKE_WORKFLOW_HANG   non-empty to leave the workflow run "running" for
                      ever, so the suite's cancel path runs
FAKE_EXEC_DETAIL     "gone" (the detail endpoint 404s for the exec run
                        once its terminal state has been served once) —
                        the run finished, then its detail is unreadable
  FAKE_TRANSCRIPT_AFTER "gone" (transcript endpoint 404s and the detail
                        carries no transcript) or "empty" (transcript
                        endpoint answers an empty list) — but only once a
                        second login has happened, which is the moment
                        the suite's transcript check reads them.
  FAKE_TRANSCRIPT_SWAP  non-empty to serve each run the other one's
                        transcript line, again only once a second login
                        has happened: check 9 passes on the unswapped
                        reads before the sign-out, and check 10 must
                        catch the swap by matching each run to its own
                        marker.

  The credential endpoints (/api/v1/credentials) store the suite's own
  test credential, and the cred fixture run's transcript echoes its
  value — the store-to-run path the line-4 check guards. Knobs:

  FAKE_CRED_CREATE_FAIL HTTP status to refuse the credential create
                        with, so the check's create step can fail
  FAKE_CRED_LEFTOVER    non-empty to pre-seed a credential under the
                        suite's fixed name, the leftover a failed pass
                        would have left behind: the check must delete it
                        before creating its own
  FAKE_CRED_RECORDS     status the cred run records instead of
                        "completed"
  FAKE_CRED_EXIT        exit code the cred run records (default 0)
  FAKE_CRED_TRANSCRIPT  "no-cred" (the transcript carries no credential
                        line: the value never reached the run) or "unset"
                        (the line says <unset>: the env var arrived
                        empty)
  FAKE_K8S_CRED_RECORDS status the k8s-cred run records instead of
                        "completed"
  FAKE_K8S_CRED_EXIT    exit code the k8s-cred run records (default 0)
  FAKE_K8S_CRED_TRANSCRIPT "wrong" to echo a value other than the
                        expected ALCOVE_SUITE_K8S_CREDENTIAL_VALUE, a secret
                        key holding something else than the runner was
                        told

The session list pages like the real Bridge: per_page capped at 100, a
"pages" count to follow, newest first. DELETE /api/v1/sessions is the bulk
endpoint: a JSON body with an ids list, terminal sessions only.
"""
import json
import math
import os
import random
import time
import uuid
from http.server import BaseHTTPRequestHandler, HTTPServer
from urllib.parse import urlparse, parse_qs
from urllib.request import Request, urlopen
from urllib.error import HTTPError, URLError


def env(name, default=""):
    return os.environ.get(name, default)


FIXTURE_AGENT = "alcove-suite-schedule-fixture"
FIXTURE_MARKER = "ALCOVE-SUITE-SCHEDULE-FIXTURE"
TIMEOUT_AGENT = "alcove-suite-timeout-fixture"
FAIL_AGENT = "alcove-suite-fail-fixture"
EXEC_AGENT = "alcove-suite-exec-fixture"
EXEC_MARKER = "ALCOVE-SUITE-EXEC-FIXTURE"
EXEC_ENV_MARKER = "alcove-suite-exec-env-marker"
CRED_AGENT = "alcove-suite-cred-fixture"
K8S_AGENT = "alcove-suite-k8scred-fixture"
CRED_NAME = "alcove-suite-cred-fixture"
OUTBOUND_AGENT = "alcove-suite-outbound-fixture"
OUTBOUND_MARKER = "ALCOVE-SUITE-OUTBOUND-FIXTURE"
MODEL_AGENT = "alcove-suite-model-fixture"
MODEL_MARKER = "ALCOVE-SUITE-MODEL-FIXTURE"
REFUSAL_AGENT = "alcove-suite-model-refusal-fixture"
PROMPT_AGENT = "alcove-suite-prompt-fixture"
PROMPT_MARKER = "ALCOVE-SUITE-PROMPT-FIXTURE"
PROMPT_REPO_NEEDLE = "# alcove-tests"
PROMPT_OS_ID = "ID=debian"

# The prompts the real fixture agents carry are read from the fixture
# files themselves, so the fake's answers and the fixtures cannot drift
# apart: the dispatched runs serve the definition's own prompt in their
# session detail, like the real Bridge (whose session detail embeds the
# session's prompt). The prompt holds every marker line, so a check that
# greps the whole detail body instead of the transcript would pass a run
# that printed nothing — which is exactly what the red cases prove it
# does not do. The dev container's os-release ID is deliberately absent:
# the prompt never names it.


def fixture_prompt(fixture_file):
    """The `prompt: |` block of a fixture agent definition, read from
    staging-tests/fixtures/.alcove/agents/<file> beside this file, so
    the fake's answers and the fixtures cannot drift apart."""
    here = os.path.dirname(os.path.abspath(__file__))
    path = os.path.join(here, "fixtures", ".alcove", "agents", fixture_file)
    lines = []
    with open(path) as f:
        in_block = False
        indent = 0
        for line in f.read().splitlines():
            if not in_block:
                if line.startswith("prompt: |"):
                    in_block = True
                continue
            # The block ends at the first line back at column 0 (the
            # next key or a comment).
            if line.strip() and not line.startswith(" "):
                break
            if not lines:
                indent = len(line) - len(line.lstrip())
            lines.append(line[indent:] if len(line) > indent else "")
    if not lines:
        raise ValueError("no prompt block in " + path)
    return "\n".join(lines).rstrip() + "\n"


def agent_prompt(kind):
    """The prompt a dispatched fixture run's session detail serves, like
    the real Bridge (whose session detail embeds the session's prompt):
    the definition's own prompt for the prompt agents, the placeholder
    the real Bridge records for executable ones."""
    if kind == "model":
        return fixture_prompt("staging-suite-model.yml")
    if kind == "model-refusal":
        return fixture_prompt("staging-suite-model-refusal.yml")
    if kind == "prompt":
        return fixture_prompt("staging-suite-prompt.yml")
    return "Executable agent: /bin/sh"
GITLAB_AGENT = "alcove-suite-gitlab-fixture"
GITLAB_MARKER = "ALCOVE-SUITE-GITLAB-FIXTURE"
WORKFLOW_NAME = "alcove-suite-workflow-fixture"
WORKFLOW_ID = "66666666-6666-6666-6666-666666666666"


def agent_run_transcript(kind, task_id, cred_value=None, extra=None):
    """The transcript lines the real fixture prints. The timeout fixture
    echoes its start marker first and then sleeps past its timeout, so
    the partial transcript carries exactly that line; the fail fixture
    prints its marker and exits; the exec fixture echoes every configured
    arg and the configured env, which is what the exec check asserts.
    The cred and k8scred fixtures add the credential lines receiver.sh
    prints: the stored credential's value (the one the suite POSTed
    before dispatching, carried through the run's environment) and the
    k8s-secret test key's expected value."""
    if kind == "timeout":
        return "ALCOVE-SUITE-TIMEOUT-FIXTURE start host=alcove-task-%s-abcde" % task_id
    if kind == "fail":
        return "ALCOVE-SUITE-FAIL-FIXTURE host=alcove-task-%s-abcde" % task_id
    if kind == "outbound":
        status = env("FAKE_OUTBOUND_STATUS", "200") or "200"
        return "%s start host=alcove-task-%s-abcde\n%s status=%s" % (
            OUTBOUND_MARKER, task_id, OUTBOUND_MARKER, status)
    if kind == "model":
        answer = "%s done" % MODEL_MARKER
        if env("FAKE_MODEL_TRANSCRIPT") == "no-marker":
            answer = "I forgot the line I was told to print."
        return answer
    if kind == "model-refusal":
        # The provider refused the call before any answer: the run's
        # transcript is the error the client saw, like the real Bridge
        # records for a failed model call. The refusal check reads the
        # proxy log, never this.
        return "API error: 404 model not found (no such model)"
    if kind == "prompt":
        # The lines the real fixture is told to print: the start marker,
        # the group repo's README head (the checkout proof), the dev
        # container's os-release ID line (the dev-container proof: a
        # value the prompt never names) and the done marker. The modes
        # drop one proof each, or all markers, like a model that did not
        # follow instructions.
        mode = env("FAKE_PROMPT_TRANSCRIPT")
        if mode == "no-marker":
            return "I forgot the lines I was told to print."
        lines = ["%s start" % PROMPT_MARKER, PROMPT_REPO_NEEDLE,
                 PROMPT_OS_ID,
                 "%s done" % PROMPT_MARKER]
        if mode == "no-repo":
            lines.pop(1)
        elif mode == "no-os-release":
            lines.pop(2)
        return "\n".join(lines)
    if kind == "gitlab":
        # The push happened when the run turned terminal; the lines carry
        # the code and branch it recorded (the real executable echoes the
        # same shapes).
        host = "alcove-task-%s-abcde" % task_id
        code = extra.get("push_code", "201") if extra else "201"
        branch = extra.get("push_branch", "") if extra else ""
        return "%s start host=%s\n%s push code=%s branch=%s\n%s done" % (
            GITLAB_MARKER, host, GITLAB_MARKER, code, branch, GITLAB_MARKER)
    host = "%s host=alcove-task-%s-abcde" % (EXEC_MARKER, task_id)
    args = "".join("\n%s arg: %s" % (EXEC_MARKER, a)
                   for a in ("--marker", EXEC_MARKER, "arg-one"))
    env_line = "%s env: ALCOVE_SUITE_FIXTURE_ENV=%s" % (EXEC_MARKER, EXEC_ENV_MARKER)
    if kind == "cred":
        # FAKE_CRED_TRANSCRIPT breaks what the check guards: "no-cred"
        # drops the credential line (the value never reached the run),
        # "unset" makes receiver.sh's <unset> fallback appear (the env
        # var arrived empty).
        mode = env("FAKE_CRED_TRANSCRIPT")
        cred_line = "%s env: ALCOVE_SUITE_STORED_CREDENTIAL=%s" % (
            EXEC_MARKER, cred_value if cred_value is not None else "<unset>")
        if mode == "no-cred":
            cred_line = None
        elif mode == "unset":
            cred_line = "%s env: ALCOVE_SUITE_STORED_CREDENTIAL=<unset>" % EXEC_MARKER
        lines = [cred_line] if cred_line else []
        return "\n".join([
            "%s args-begin" % EXEC_MARKER, args.strip(), "%s args-end" % EXEC_MARKER,
            *lines, env_line, host, "%s done" % EXEC_MARKER])
    if kind == "k8scred":
        # The expected value arrives with the suite's own settings (the
        # runner passes it to both sides); FAKE_K8S_CRED_TRANSCRIPT="wrong"
        # serves a different value, a secret whose key holds something
        # else than the runner was told.
        value = env("ALCOVE_SUITE_K8S_CREDENTIAL_VALUE")
        if env("FAKE_K8S_CRED_TRANSCRIPT") == "wrong":
            value = "wrong-value"
        k8s_line = "%s env: ALCOVE_SUITE_K8S_CREDENTIAL=%s" % (EXEC_MARKER, value)
        return "%s args-begin\n%s\n%s args-end\n%s\n%s\n%s done" % (
            EXEC_MARKER, args.strip(), EXEC_MARKER, k8s_line, env_line, host)
    mode = env("FAKE_EXEC_TRANSCRIPT")
    if mode == "no-args":
        return env_line + "\n" + host
    if mode == "no-env":
        return "%s args-begin\n%s\n%s args-end\n%s" % (EXEC_MARKER, args.strip(), EXEC_MARKER, host)
    return "%s args-begin\n%s\n%s args-end\n%s\n%s done" % (
        EXEC_MARKER, args.strip(), EXEC_MARKER, env_line, host)


def materialize_agent_run(sess):
    """A dispatched fixture run's state at serve time. It is "running"
    for the first FAKE_AGENT_RUN_POLLS detail reads, then terminal with
    the state the tests chose (defaults: the real behavior — "timeout"
    with no exit code for the timeout fixture, "error" with exit code 7
    for the fail one, "completed" with exit code 0 for the exec one)."""
    out = dict(sess)
    if out["polls"] <= int(env("FAKE_AGENT_RUN_POLLS", "1")):
        out["status"] = "running"
        out.pop("exit_code", None)
        out.pop("finished_at", None)
        return out
    if out["kind"] == "timeout":
        out["status"] = env("FAKE_TIMEOUT_RECORDS", "timeout") or "timeout"
    elif out["kind"] == "exec":
        out["status"] = env("FAKE_EXEC_RECORDS", "completed") or "completed"
        out["exit_code"] = int(env("FAKE_EXEC_EXIT", "0") or 0)
    elif out["kind"] == "cred":
        out["status"] = env("FAKE_CRED_RECORDS", "completed") or "completed"
        out["exit_code"] = int(env("FAKE_CRED_EXIT", "0") or 0)
    elif out["kind"] == "k8scred":
        out["status"] = env("FAKE_K8S_CRED_RECORDS", "completed") or "completed"
        out["exit_code"] = int(env("FAKE_K8S_CRED_EXIT", "0") or 0)
    elif out["kind"] == "model":
        out["status"] = env("FAKE_MODEL_RECORDS", "completed") or "completed"
        out["exit_code"] = int(env("FAKE_MODEL_EXIT", "0") or 0)
    elif out["kind"] == "model-refusal":
        out["status"] = env("FAKE_REFUSAL_RECORDS", "error") or "error"
        out["exit_code"] = int(env("FAKE_REFUSAL_EXIT", "1") or 1)
    elif out["kind"] == "prompt":
        out["status"] = env("FAKE_PROMPT_RECORDS", "completed") or "completed"
        out["exit_code"] = int(env("FAKE_PROMPT_EXIT", "0") or 0)
    elif out["kind"] == "outbound":
        out["status"] = env("FAKE_OUTBOUND_RECORDS", "completed") or "completed"
        out["exit_code"] = int(env("FAKE_OUTBOUND_EXIT", "0") or 0)
    elif out["kind"] == "gitlab":
        # The push runs once, when the run first turns terminal, and its
        # result is recorded on the session itself so the transcript
        # lines match what actually happened in the fake GitLab.
        if "push_branch" not in sess:
            if env("FAKE_GITLAB_MODE") == "push-refused":
                sess["push_code"] = "400"
                sess["push_branch"] = ""
            else:
                branch, code = gitlab_publish()
                sess["push_branch"] = branch
                sess["push_code"] = str(code)
                state_line({"event": "gitlab-push", "branch": branch,
                            "code": code})
        out["push_branch"] = sess["push_branch"]
        out["push_code"] = sess["push_code"]
        out["status"] = "completed" if out["push_code"].startswith("2") \
            else env("FAKE_GITLAB_RECORDS", "error")
        out["exit_code"] = 0 if out["status"] == "completed" \
            else int(env("FAKE_GITLAB_EXIT", "9") or 9)
    else:
        out["status"] = env("FAKE_FAIL_RECORDS", "error") or "error"
        out["exit_code"] = int(env("FAKE_FAIL_EXIT", "7") or 7)
    out["finished_at"] = iso(time.time())
    return out


def proxy_log_entries(sess):
    """The proxy-log entries a dispatched run's endpoint answers with,
    in the real ProxyLogEntry shape the Gate writes and the real
    Bridge's proxy-log endpoint serves (no "events" key: the real
    answer is only session_id and proxy_log). The model call's entry
    carries the upstream's response status, like the real Gate since
    goal 6: 200 for the model fixture, 404 for the refusal fixture (the
    provider's own model-not-found refusal; the Gate's answer to the
    client is the same 404 there, but the entry keeps the two statuses
    in their own fields). FAKE_PROXY_LOG picks the model call's case:
    "" (default) the call's own entry, "late" the same entry arriving a
    few reads after the run finished (the Gate flushes every 5 s, so a
    read can land before the write), "empty" nothing at all (the call
    bypassed the Gate), "unrelated" only an entry the model call did
    not make (a GitHub fetch), "no-upstream" the call's own entry
    without the upstream status (the pre-goal-6 Gate), which must not
    pass the check. FAKE_REFUSAL_LOG picks the refusal run's case the
    same way ("" the refused call's own 404 entry, "no-upstream", or
    "empty")."""
    if sess["kind"] == "model-refusal":
        mode = env("FAKE_REFUSAL_LOG")
        code = 404
    else:
        mode = env("FAKE_PROXY_LOG")
        code = 200
    if mode == "empty":
        return []
    entry = {"timestamp": sess["started_at"], "method": "POST",
             "url": "https://model.provider.invalid/v1/messages",
             "service": "llm", "operation": "v1/messages",
             "decision": "allow", "status_code": code,
             "upstream_status_code": code,
             "session_id": sess["id"]}
    if mode == "no-upstream":
        entry.pop("upstream_status_code")
    if mode == "unrelated":
        return [{"timestamp": sess["started_at"], "method": "POST",
                 "url": "https://github.com/alcove-ai/alcove-tests.git"
                        "/git-upload-pack",
                 "service": "github", "operation": "git",
                 "decision": "allow", "status_code": 200,
                 "session_id": sess["id"]}]
    if mode == "late":
        reads = sess.get("proxy_log_reads", 0) + 1
        sess["proxy_log_reads"] = reads
        if reads <= 2:
            return []
    return [entry]


def transcript_hidden(server):
    """Whether the transcript endpoint stops serving, once a second login
    has happened (the moment the suite's transcript check reads)."""
    after = env("FAKE_TRANSCRIPT_AFTER")
    return bool(after) and server.logins >= 2


def agent_run_transcripts(server, sess):
    """The transcript body served for a dispatched fixture run: hidden or
    empty when the test asked for it, the marker line otherwise."""
    kind = sess["kind"]
    if transcript_hidden(server):
        if env("FAKE_TRANSCRIPT_AFTER") == "gone":
            return None
        return []
    if env("FAKE_TRANSCRIPT_SWAP") and server.logins >= 2:
        kind = "fail" if kind == "timeout" else "timeout"
    return [{"type": "text",
             "content": agent_run_transcript(kind, sess["task_id"],
                                             server.cred_value, sess),
             "timestamp": sess["started_at"], "source": "executable"}]


def quote_plus(text):
    out = []
    for ch in str(text):
        if ch.isalnum() or ch in "._-~":
            out.append(ch)
        else:
            out.append("%%%02X" % ord(ch))
    return "".join(out)


def gitlab_api(method, path, payload=None):
    """One call into the fake GitLab, the same shape the real fixture
    executable and the real bridge action use: JSON bodies with
    Content-Type: application/json, and the project path URL-encoded
    (%2F) in the URL. Returns (status, body); status 0 means
    unreachable, which the callers report the way the run's transcript
    would."""
    base = env("FAKE_GITLAB_URL")
    if not base:
        return 0, "no fake gitlab configured"
    url = base.rstrip("/") + path
    headers = {"PRIVATE-TOKEN": env("FAKE_GITLAB_TOKEN",
                                    "alcove-suite-gitlab-test-token")}
    data = None
    if payload is not None:
        data = json.dumps(payload).encode()
        headers["Content-Type"] = "application/json"
    req = Request(url, data=data, headers=headers, method=method)
    try:
        with urlopen(req, timeout=10) as resp:
            return resp.status, resp.read().decode()
    except HTTPError as e:
        return e.code, e.read().decode()
    except URLError as e:
        return 0, str(e)


def gitlab_project():
    return env("FAKE_GITLAB_PROJECT", "alcove-suite/throwaway")


def gitlab_project_path():
    """The project as the real callers put it in the URL: the path with
    its slash encoded as %2F, never a raw slash."""
    return gitlab_project().replace("/", "%2F")


def gitlab_publish():
    """The publish side of the gitlab fixture run and the workflow's
    agent step: create a marker commit on a new branch through the API,
    exactly as the real executable does (JSON body, actions as a JSON
    array, %2F-encoded project). Returns (branch, http code)."""
    rand = uuid.uuid4().hex[:12]
    branch = "alcove-suite-gitlab-" + rand
    message = "%s %s" % (GITLAB_MARKER, rand)
    code, _body = gitlab_api(
        "POST", "/api/v4/projects/%s/repository/commits" %
        gitlab_project_path(),
        payload={"branch": branch, "start_branch": "main",
                 "commit_message": message,
                 "actions": [{"action": "create",
                              "file_path": "suite-marker-%s.txt" % rand,
                              "content": rand}]})
    return branch, code


def gitlab_open_mr(branch, title):
    code, _body = gitlab_api(
        "POST", "/api/v4/projects/%s/merge_requests" %
        gitlab_project_path(),
        payload={"source_branch": branch, "target_branch": "main",
                 "title": title})
    return code


def workflow_steps(run, mat):
    """The run's steps as the API serves them, in the real
    WorkflowRunStep JSON shape: the agent step carries the session the
    engine dispatched (run["publish_session"]), the bridge step has no
    session (session_id is omitempty), and statuses are the engine's
    (succeeded maps to completed), not the bridge action result's.
    The bridge step completed only when the MR was really opened.
    Takes the already-materialized run: the real Bridge stores the run
    and its steps, so one read never mixes a pre-step state into a
    post-step run."""
    outputs = mat.get("step_outputs", {}).get("publish", {})
    if env("FAKE_WORKFLOW_MODE") == "no-output":
        outputs = {}
    sess = run.get("publish_session", "")
    done = mat["status"] in ("completed", "failed")
    steps = [{"id": str(uuid.uuid4()), "run_id": run["id"],
              "step_id": "publish", "session_id": sess,
              "status": "completed" if done else "running",
              "outputs": outputs if done else {},
              "iteration": 1 if done else 0, "retry_count": 0}]
    if mat["status"] == "completed":
        steps.append({"id": str(uuid.uuid4()), "run_id": run["id"],
                      "step_id": "open-mr",
                      "status":
                      "completed" if run.get("mr_opened") else "failed",
                      "iteration": 1, "retry_count": 0})
    else:
        steps.append({"id": str(uuid.uuid4()), "run_id": run["id"],
                      "step_id": "open-mr", "status": "pending",
                      "iteration": 0, "retry_count": 0})
    return steps


def materialize_workflow_run(run):
    """A workflow run's state at serve time: "running" for the first
    FAKE_WORKFLOW_POLLS reads, then the simulated pass runs once — the
    agent step publishes the marker branch, the bridge step opens the
    draft MR — and the run completes. FAKE_WORKFLOW_HANG keeps it
    running for the suite's cancel path."""
    out = dict(run)
    out["polls"] = out.get("polls", 0) + 1
    run["polls"] = out["polls"]
    if out["status"] != "running" or env("FAKE_WORKFLOW_HANG"):
        out.pop("polls", None)
        return out
    if out["polls"] <= int(env("FAKE_WORKFLOW_POLLS", "1")):
        out["status"] = "running"
        return out
    # The pass runs once: publish, then open-mr.
    branch, code = gitlab_publish()
    run["branch"] = branch
    state_line({"event": "workflow-publish", "branch": branch,
                "code": code})
    outputs = {"branch": branch, "project": gitlab_project()}
    if env("FAKE_WORKFLOW_MODE") == "no-output":
        outputs = {}
    run["status"] = "completed"
    if not branch:
        run["status"] = "failed"
    # Stored on the run (not just the returned copy): the run-detail
    # handler materializes twice (workflow_run, then steps), and the
    # second pass must still see the outputs the agent step produced.
    run["step_outputs"] = {"publish": outputs}
    # With no outputs the bridge step has nothing to template: no merge
    # request is opened and the step fails, which is the point of the
    # suite's no-output case (outputs were not passed on).
    if outputs and env("FAKE_WORKFLOW_MODE") != "no-mr":
        mr_code = gitlab_open_mr(
            branch, "ALCOVE-SUITE-WORKFLOW-FIXTURE draft merge request")
    else:
        mr_code = 0
    run["mr_opened"] = 201 <= int(mr_code or 0) < 300
    state_line({"event": "workflow-open-mr", "branch": branch,
                "code": mr_code, "opened": run["mr_opened"]})
    out = dict(run)
    out.pop("polls", None)
    return out


def iso(epoch):
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(epoch))


def parse_iso(text):
    # The suite sends "YYYY-MM-DDTHH:MM:SSZ" (from date -u +%Y-%m-%dT%H:%M:%SZ);
    # started_at values this fake serves are the same shape.
    import calendar
    try:
        return calendar.timegm(time.strptime(text, "%Y-%m-%dT%H:%M:%SZ"))
    except ValueError:
        return 0


def make_fixture_run(started_at):
    sid, tid = str(uuid.uuid4()), str(uuid.uuid4())
    return {
        "id": sid, "task_id": tid, "submitter": "scheduler",
        "prompt": "", "status": "running",
        "started_at": iso(started_at),
        "task_name": FIXTURE_AGENT, "trigger_type": "cron",
    }


def near(a, b, slot):
    return b != 0 and abs(a - b) < slot / 2


def phase_for(boundary, slot):
    """How far into its slot a boundary's run lands, in seconds. A real
    scheduler never fires on the boundary: the Bridge ticks every 60 s from
    whenever it started, so a slot's run lands up to a minute in, at a phase
    that moves with every restart. Deterministic per boundary, so a history
    the tests walk is stable across listings."""
    cap = min(float(env("FAKE_SCHEDULE_PHASE_MAX", "60") or 60), slot / 2.0)
    return random.Random(int(boundary)).uniform(0, cap)


def materialize(sess):
    """A fixture run's state at serve time. Like a real run, it is
    "running" from its start until it finishes: after the hold (default 0)
    it becomes completed with exit code 0 and a finished_at. A slot marked
    stuck never finishes."""
    out = dict(sess)
    out.pop("appears_at", None)
    st = parse_iso(out["started_at"])
    slot = int(env("FAKE_FIXTURE_SLOT", "60"))
    stuck_at = float(env("FAKE_STUCK_AT", "0") or 0)
    if near(st, stuck_at, slot):
        out["status"] = "running"
        return out
    hold = max(float(env("FAKE_FIXTURE_RUN_HOLD", "0") or 0), 0.0)
    if st + hold > time.time():
        out["status"] = "running"
        return out
    out["status"] = "completed"
    out["exit_code"] = 0
    out["finished_at"] = iso(st + hold)
    return out


def load_seeded_fixture():
    # Seeded runs are normalized to bare fixture runs: their life cycle is
    # governed by the hold and stuck settings like any other.
    out = []
    for s in json.loads(env("FAKE_SEEDED_SCHEDULE_SESSIONS", "[]")):
        s = dict(s)
        s.setdefault("submitter", "scheduler")
        s.setdefault("prompt", "")
        s["task_name"] = FIXTURE_AGENT
        s["status"] = "running"
        s.pop("exit_code", None)
        s.pop("finished_at", None)
        out.append(s)
    return out


def fixture_sessions(server):
    """The fixture runs the scheduler created, plus the seeded ones.

    Modes (FAKE_SCHEDULE_MODE):
      once    fire a single run at the first slot boundary after attach
      double  like once, but two runs in the same slot (the doubling bug)
      every   one run for every slot boundary, from FAKE_EVERY_SPAN
              seconds before attach (default 60) through now (as if the
              schedule had been running all along) — for the survival
              check's history
      never   never fire
    FAKE_SCHEDULE_HOLE_AT / FAKE_DOUBLE_AT / FAKE_STUCK_AT take an epoch
    boundary and make that slot empty / doubled / never finishing.
    Fires land at a phase into the slot (see phase_for), like a real
    scheduler whose 60 s tick started at a random point; the slot length
    comes from FAKE_FIXTURE_SLOT (the suite is told the same number).
    """
    mode = env("FAKE_SCHEDULE_MODE", "once")
    now = time.time()
    # A seeded run may carry "appears_at" (an epoch): it is absent from
    # every listing until then — a run whose record shows up late, after
    # the suite already counted its slot.
    seeded = [s for s in server.seeded_fixture
              if s["id"] not in server.deleted
              and float(s.get("appears_at", 0) or 0) <= now]
    if not server.fixture_attached or mode == "never":
        return [materialize(s) for s in seeded]
    slot = int(env("FAKE_FIXTURE_SLOT", "60"))
    hole = float(env("FAKE_SCHEDULE_HOLE_AT", "0") or 0)
    double_at = float(env("FAKE_DOUBLE_AT", "0") or 0)
    if mode == "every":
        span = float(env("FAKE_EVERY_SPAN", "60") or 60)
        b = math.ceil((server.attach_time - span) / slot) * slot
        while b <= now:
            if not near(b, hole, slot):
                count = 2 if near(b, double_at, slot) else 1
                fire = b + phase_for(b, slot)
                if fire <= now:
                    for j in range(count):
                        key = "%d/%d" % (int(b), j)
                        if key not in server.fixture_fired:
                            sess = make_fixture_run(fire)
                            server.fixture_fired.add(key)
                            server.fixture_sessions[sess["id"]] = sess
            b += slot
    elif server.fire_at is not None and now >= server.fire_at and \
            "once" not in server.fixture_fired:
        count = 2 if mode == "double" else 1
        for j in range(count):
            sess = make_fixture_run(server.fire_at)
            server.fixture_sessions[sess["id"]] = sess
        server.fixture_fired.add("once")
    return [materialize(s) for s in seeded + list(server.fixture_sessions.values())]


def fixture_detail(sess):
    """A fixture run's detail, with the transcript line the real
    executable prints: the marker and the task pod's hostname. The real
    executable prints the marker first and then sleeps, so the transcript
    line is there once the run completes."""
    out = dict(sess)
    out["transcript"] = [
        {"type": "text", "content": "%s host=alcove-task-%s-abcde"
         % (FIXTURE_MARKER, sess["task_id"]),
         "timestamp": sess["started_at"], "source": "executable"},
    ]
    return out


def go_escape(s):
    """Encode a string the way Go's encoding/json does with its default HTML
    escaping — exactly what the real Bridge's writeJSON emits: backslash and
    quote, the named control escapes, other control characters as \\u00XX,
    and the HTML characters as \\u003c, \\u003e, \\u0026."""
    out = []
    for ch in s:
        o = ord(ch)
        if ch == "\\":
            out.append("\\\\")
        elif ch == '"':
            out.append('\\"')
        elif ch == "\n":
            out.append("\\n")
        elif ch == "\r":
            out.append("\\r")
        elif ch == "\t":
            out.append("\\t")
        elif ch == "\b":
            out.append("\\b")
        elif ch == "\f":
            out.append("\\f")
        elif o < 0x20:
            out.append("\\u%04x" % o)
        elif ch == "<":
            out.append("\\u003c")
        elif ch == ">":
            out.append("\\u003e")
        elif ch == "&":
            out.append("\\u0026")
        else:
            out.append(ch)
    return "".join(out)


def state_line(event):
    path = env("FAKE_STATE_FILE")
    if path:
        with open(path, "a") as f:
            f.write(json.dumps(event) + "\n")


def int_arg(q, name, default):
    try:
        return int(q.get(name, [str(default)])[0])
    except ValueError:
        return default


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *a):  # silence the default request logging
        pass

    def _json(self, code, obj):
        # Compact separators: the real Bridge serves Go's encoding/json,
        # which puts no spaces after colons, and the suite greps for
        # compact keys like "status":"healthy".
        self._raw(code, json.dumps(obj, separators=(",", ":")))

    def _raw(self, code, text):
        body = text.encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def _body(self):
        n = int(self.headers.get("Content-Length") or 0)
        return self.rfile.read(n).decode() if n else ""

    def _paged(self, sess, q):
        # The real Bridge: per_page capped at 100, a pages count, newest
        # first (ORDER BY started_at DESC).
        per_page = min(max(int_arg(q, "per_page", 50), 1), 100)
        page = max(int_arg(q, "page", 1), 1)
        sess = sorted(sess, key=lambda x: parse_iso(x["started_at"]), reverse=True)
        total = len(sess)
        pages = max((total + per_page - 1) // per_page, 1)
        chunk = sess[(page - 1) * per_page: page * per_page]
        self._json(200, {"sessions": chunk, "count": len(chunk),
                         "total": total, "page": page, "per_page": per_page,
                         "pages": pages})

    def do_GET(self):
        if self.path == "/api/v1/health":
            self._json(200, json.loads(env("FAKE_HEALTH",
                '{"status":"healthy","runtime":"kubernetes","db":true,"version":"9.9.9"}')))
            return
        if self.path.startswith("/api/v1/schedules"):
            # The fixture schedule exists once the suite has attached the
            # fixture repository (and the fake is not told to hide it).
            scheds = []
            if self.server.fixture_attached and not env("FAKE_HIDE_SCHEDULE"):
                scheds = [{
                    "id": "55555555-5555-5555-5555-555555555555",
                    "name": FIXTURE_AGENT,
                    "cron": "*/5 * * * *",
                    "prompt": "",
                    "enabled": True,
                    "source": "yaml",
                }]
            self._json(200, {"schedules": scheds, "count": len(scheds)})
            return
        if self.path.startswith("/api/v1/sessions?"):
            q = parse_qs(urlparse(self.path).query)
            agent = q.get("agent", [""])[0]
            since = q.get("since", [""])[0]
            if agent == FIXTURE_AGENT:
                # The suite's schedule checks: fixture runs only, filtered
                # by started_at >= since like the real Bridge.
                sess = fixture_sessions(self.server)
                if since:
                    s = parse_iso(since)
                    sess = [x for x in sess if parse_iso(x["started_at"]) >= s]
                self._paged(sess, q)
                return
            # The list the suite sees: the seeded leftovers (minus any the
            # suite already deleted, like a real Bridge) plus every session
            # created during the run.
            seeded = [s for s in json.loads(env("FAKE_LEFTOVERS", "[]"))
                      if s["id"] not in self.server.deleted]
            sessions = seeded + list(self.server.sessions.values()) \
                + [materialize_agent_run(s) for s in
                   self.server.agent_runs.values()] \
                + fixture_sessions(self.server)
            self._paged(sessions, q)
            return
        if self.path.startswith("/api/v1/sessions/") and \
                self.path.split("?")[0].endswith("/transcript"):
            sid = self.path.split("/")[4].split("?")[0]
            sess = self.agent_run(sid)
            if sess is not None:
                events = agent_run_transcripts(self.server, sess)
                if events is None:
                    self._json(404, {"error": "session or transcript not found"})
                else:
                    self._json(200, {"session_id": sid, "transcript": events})
                return
            self._json(404, {"error": "session or transcript not found"})
            return
        if self.path.startswith("/api/v1/sessions/") and \
                self.path.split("?")[0].endswith("/proxy-log"):
            sid = self.path.split("/")[4].split("?")[0]
            # No materialize/poll count here: fail_detail reads the proxy
            # log after the run already finished failing, and its read must
            # not disturb the poll-counting the checks around it rely on.
            sess = self.server.agent_runs.get(sid)
            if sess is None:
                self._json(404, {"error": "session or proxy log not found"})
                return
            self._json(200, {"session_id": sid,
                             "proxy_log": proxy_log_entries(sess)})
            return
        if self.path.startswith("/api/v1/sessions/"):
            sid = self.path.split("/")[4].split("?")[0]
            detail = self.session_detail(sid)
            if detail is None:
                self._json(404, {"error": "session not found"})
                return
            self._json(200, detail)
            return
        if self.path.startswith("/api/v1/user/settings/agent-repos"):
            self._json(200, {"repos": self.server.repos})
            return
        if self.path == "/api/v1/credentials":
            creds = list(self.server.creds.values())
            self._json(200, {"credentials": creds, "count": len(creds)})
            return
        if self.path.startswith("/api/v1/credentials/"):
            cid = self.path.split("/")[4].split("?")[0]
            cred = self.server.creds.get(cid)
            if cred is None:
                self._json(404, {"error": "credential not found"})
                return
            self._json(200, cred)
        if self.path == "/api/v1/workflows":
            # The real stored definition shape (Go marshals the embedded
            # WorkflowDefinition first, so "name" and the stored "id"
            # are never adjacent and the step ids inside are short
            # names, not uuids). The Go drift test pins this against
            # the real type.
            self._json(200, {"workflows": [{
                "name": WORKFLOW_NAME,
                "workflow": [
                    {"id": "publish", "agent": GITLAB_AGENT,
                     "outputs": ["branch", "project"]},
                    {"id": "open-mr", "type": "bridge",
                     "action": "create-merge-request",
                     "depends": "publish.Succeeded",
                     "inputs": {"project": "{{steps.publish.outputs.project}}",
                                "source_branch": "{{steps.publish.outputs.branch}}",
                                "target_branch": "main",
                                "title": "ALCOVE-SUITE-WORKFLOW-FIXTURE draft merge request",
                                "draft": True}},
                ],
                "id": WORKFLOW_ID, "source_key": "fixture",
                "last_synced": iso(time.time()),
            }], "count": 1})
            return
        if self.path.startswith("/api/v1/workflow-runs/"):
            run_id = self.path.split("/")[4].split("?")[0]
            rest = self.path.split("?")[0].split("/", 5)
            if len(rest) > 5 and rest[5] == "cancel":
                self._json(404, {"error": "cancel is POST only"})
                return
            run = self.server.workflow_runs.get(run_id)
            if run is None:
                self._json(404, {"error": "workflow run not found"})
                return
            # Materialize once, then serve: key order matches the real
            # Bridge (Go marshals the response map with sorted keys, so
            # "steps" precedes "workflow_run"), and the run and its
            # steps come from one consistent state, like the stored
            # real ones.
            mat = materialize_workflow_run(run)
            self._json(200, {
                "steps": workflow_steps(run, mat),
                "workflow_run": mat})
            return
        self._json(404, {"error": "not found: " + self.path})

    def agent_run(self, sid):
        """The dispatched fixture run with this id, materialized (its
        polls counted, its terminal state applied), or None."""
        sess = self.server.agent_runs.get(sid)
        if sess is None:
            return None
        sess["polls"] = sess.get("polls", 0) + 1
        out = materialize_agent_run(sess)
        events = agent_run_transcripts(self.server, sess)
        if events is not None:
            out["transcript"] = events
        return out

    def session_status(self, sid):
        if sid in self.server.agent_runs:
            return materialize_agent_run(self.server.agent_runs[sid])["status"]
        if sid in self.server.fixture_sessions:
            return materialize(self.server.fixture_sessions[sid])["status"]
        for s in self.server.seeded_fixture:
            if s["id"] == sid:
                return materialize(s)["status"]
        if sid in self.server.sessions:
            return self.server.sessions[sid].get("status", "running")
        for s in json.loads(env("FAKE_LEFTOVERS", "[]")):
            if s["id"] == sid:
                return s.get("status", "running")
        return None

    def session_detail(self, sid):
        # A dispatched fixture run: served with its transcript (unless the
        # test hid it), its polls counted so it turns terminal in its own
        # time.
        if sid in self.server.agent_runs:
            sess = self.server.agent_runs[sid]
            # FAKE_EXEC_DETAIL="gone": the exec run's terminal state is
            # served once (agent_wait_terminal sees it finish), and every
            # detail read after that 404s — a run that finished whose
            # detail became unreadable.
            if sess.get("kind") == "exec" and env("FAKE_EXEC_DETAIL") == "gone" \
               and sess.get("polls", 0) > int(env("FAKE_AGENT_RUN_POLLS", "1")) + 1:
                return None
            return self.agent_run(sid)
        # Fixture runs served with their transcript.
        if sid in self.server.fixture_sessions:
            return fixture_detail(materialize(self.server.fixture_sessions[sid]))
        seeded_fixture = {s["id"]: s for s in self.server.seeded_fixture}
        if sid in seeded_fixture:
            return fixture_detail(materialize(seeded_fixture[sid]))
        # Sessions created during the run; leftovers are served from the
        # seeded list as running unless the seed says otherwise.
        seeded = {s["id"]: s for s in json.loads(env("FAKE_LEFTOVERS", "[]"))}
        if sid in seeded:
            return seeded[sid]
        sess = self.server.sessions[sid]
        sess["polls"] = sess.get("polls", 0) + 1
        mode = env("FAKE_SESSION_MODE", "complete")
        if sess["polls"] <= int(env("FAKE_COMPLETION_POLLS", "1")):
            sess["status"] = "running"
            return sess
        if mode == "never":
            sess["status"] = "running"
            return sess
        if mode == "error":
            sess["status"] = "error"
            return sess
        # A finished session: exit code 0 and a transcript with the marker
        # line the task would have printed, host proof included.
        marker = sess["marker"]
        if mode == "wrong-marker":
            marker = "ALCOVE-SUITE-MARKER-someothermarker0000"
        host = "alcove-task-%s-abcde" % sess["task_id"]
        if mode == "wrong-host":
            host = "somewhere-else"
        sess["status"] = "completed"
        sess["exit_code"] = 0
        sess["transcript"] = [
            {"type": "text", "content": "%s host=%s" % (marker, host),
             "timestamp": "2026-12-26T00:00:00Z", "source": "executable"},
        ]
        return sess

    def do_POST(self):
        body = self._body()
        if self.path == "/api/v1/auth/login":
            want = env("FAKE_CREDENTIALS", "suite:s3cret-p4ssw0rd").split(":", 1)
            try:
                req = json.loads(body)
            except ValueError:
                req = {}
            fail = env("FAKE_LOGIN_FAIL")
            if fail:
                # 500 leaks the submitted password into the body on purpose,
                # in every form run.sh must mask: the parsed password
                # re-encoded exactly the way the real Bridge's writeJSON
                # would (Go's encoder with default HTML escaping, single
                # backslashes), and the raw request body re-encoded the same
                # way — which doubles the password's own escapes, since the
                # body already carries them. The tests assert run.sh masks
                # all of it out of its own output.
                self._raw(int(fail), '{"error":"boom with %s (raw: %s)"}'
                          % (go_escape(req.get("password", "")),
                             go_escape(body)))
                return
            if [req.get("username"), req.get("password")] != want:
                self._json(401, {"error": "bad credentials"})
                return
            self.server.logins += 1
            state_line({"event": "login-ok", "username": req.get("username")})
            self._json(200, {"token": "fake-token-123", "username": req.get("username"),
                             "is_admin": False})
            return
        if self.path == "/api/v1/sessions":
            req = json.loads(body)
            marker = "ALCOVE-SUITE-MARKER-UNKNOWN"
            for arg in req.get("executable", {}).get("args", []):
                for piece in arg.split("'"):
                    if "ALCOVE-SUITE-MARKER-" in piece:
                        marker = piece
            sid, tid = str(uuid.uuid4()), str(uuid.uuid4())
            self.server.sessions[sid] = {
                "id": sid, "task_id": tid, "submitter": "suite",
                "prompt": req.get("prompt", ""),
                "status": "running", "started_at": "2026-12-26T00:00:00Z",
                "transcript_event_count": 0, "proxy_event_count": 0,
                "marker": marker,
            }
            state_line({"event": "created", "id": sid, "task_id": tid,
                        "timeout": req.get("timeout")})
            self._json(201, self.server.sessions[sid])
            return
        if self.path == "/api/v1/agent-definitions/sync":
            self._json(200, {"synced": True})
            return
        if self.path == "/api/v1/credentials":
            # The suite's own test credential: stored (never encrypted,
            # it is a dummy marker), served back, deleted by the check.
            req = json.loads(body)
            fail = env("FAKE_CRED_CREATE_FAIL")
            if fail:
                self._raw(int(fail), '{"error":"create refused"}')
                return
            cid = str(uuid.uuid4())
            cred = {"id": cid, "name": req.get("name", ""),
                    "provider": req.get("provider", ""),
                    "auth_type": req.get("auth_type", "")}
            self.server.creds[cid] = cred
            if cred["name"] == CRED_NAME:
                self.server.cred_value = req.get("credential", "")
            state_line({"event": "cred-create", "name": cred["name"], "id": cid})
            self._json(201, cred)
            return
        if self.path == "/api/v1/workflow-runs":
            req = json.loads(body)
            if req.get("workflow_id") != WORKFLOW_ID:
                self._json(500, {"error": "workflow not found: " +
                                 str(req.get("workflow_id"))})
                return
            run = {"id": str(uuid.uuid4()), "workflow_id": WORKFLOW_ID,
                   "status": "running", "trigger_type":
                   req.get("trigger_type", "manual"),
                   "polls": 0, "branch": "", "mr_opened": False,
                   "created_at": iso(time.time())}
            # The engine dispatches the workflow's agent step as a real
            # session; the fake creates one too, so the suite can (and
            # must) delete it by the step's session_id, pass or fail.
            psid, ptid = str(uuid.uuid4()), str(uuid.uuid4())
            run["publish_session"] = psid
            self.server.agent_runs[psid] = {
                "id": psid, "task_id": ptid, "submitter": "workflow",
                "prompt": "Executable agent: /bin/sh",
                "status": "running", "started_at": iso(time.time()),
                "task_name": GITLAB_AGENT, "kind": "gitlab", "polls": 0,
            }
            self.server.workflow_runs[run["id"]] = run
            state_line({"event": "workflow-run", "id": run["id"],
                        "publish_session": psid})
            self._json(201, {"id": run["id"], "status": "running",
                             "workflow_id": WORKFLOW_ID})
            return
        if self.path.startswith("/api/v1/workflow-runs/") and \
                self.path.split("?")[0].endswith("/cancel"):
            run_id = self.path.split("/")[4].split("?")[0]
            run = self.server.workflow_runs.get(run_id)
            if run is None:
                self._json(404, {"error": "workflow run not found"})
                return
            run["status"] = "cancelled"
            state_line({"event": "workflow-cancel", "id": run_id})
            self._json(200, {"status": "cancelled", "run_id": run_id})
            return
        if self.path.startswith("/api/v1/agent-definitions/") and \
                self.path.endswith("/run"):
            name = self.path.split("/")[4]
            kind = {TIMEOUT_AGENT: "timeout", FAIL_AGENT: "fail",
                    EXEC_AGENT: "exec", CRED_AGENT: "cred",
                    K8S_AGENT: "k8scred", OUTBOUND_AGENT: "outbound",
                    MODEL_AGENT: "model", REFUSAL_AGENT: "model-refusal",
                    PROMPT_AGENT: "prompt",
                    GITLAB_AGENT: "gitlab"}.get(name)
            if env("FAKE_HIDE_AGENT_DEFS"):
                kind = None
            if kind is None:
                self._json(404, {"error": "agent definition not found: " + name})
                return
            sid, tid = str(uuid.uuid4()), str(uuid.uuid4())
            self.server.agent_runs[sid] = {
                "id": sid, "task_id": tid, "submitter": "suite",
                "prompt": "Executable agent: /bin/sh",
                "status": "running", "started_at": iso(time.time()),
                "task_name": name, "kind": kind, "polls": 0,
            }
            self.server.agent_runs[sid]["prompt"] = agent_prompt(kind)
            state_line({"event": "agent-run", "agent": name, "id": sid})
            self._json(201, {"session_id": sid, "status": "running",
                             "started_at": self.server.agent_runs[sid]["started_at"]})
            return
        self._json(404, {"error": "not found"})

    def do_PUT(self):
        body = self._body()
        if self.path.startswith("/api/v1/user/settings/agent-repos"):
            req = json.loads(body)
            self.server.repos = req.get("repos", [])
            # Attaching the fixture repository creates the schedule; its
            # first slot fires at the next slot boundary plus a phase (a
            # real scheduler's tick lands mid-slot, never on the boundary).
            for repo in self.server.repos:
                if repo.get("name") == "alcove-suite-fixture":
                    if not self.server.fixture_attached:
                        slot = int(env("FAKE_FIXTURE_SLOT", "60"))
                        delay = float(env("FAKE_SCHEDULE_DELAY", "1"))
                        boundary = math.ceil((time.time() + delay) / slot) * slot
                        self.server.fire_at = float(boundary) + phase_for(boundary, slot)
                        self.server.fixture_attached = True
                        self.server.attach_time = time.time()
                    break
            state_line({"event": "repos-put",
                        "repos": [r.get("name") for r in self.server.repos]})
            self._json(200, {"repos": self.server.repos})
            return
        self._json(404, {"error": "not found"})

    def do_DELETE(self):
        if self.path.startswith("/api/v1/credentials/"):
            cid = self.path.split("/")[4].split("?")[0]
            if cid not in self.server.creds:
                self._json(404, {"error": "credential not found"})
                return
            del self.server.creds[cid]
            state_line({"event": "cred-delete", "id": cid})
            self._json(200, {"deleted": True})
            return
        if self.path.split("?")[0] == "/api/v1/sessions":
            # The bulk endpoint: an ids list, terminal sessions only, like
            # the real Bridge.
            try:
                req = json.loads(self._body() or "{}")
            except ValueError:
                req = {}
            ids = req.get("ids") or []
            terminal = ("completed", "error", "timeout", "cancelled")
            deleted = []
            for sid in ids:
                if sid in self.server.deleted:
                    continue
                if self.session_status(sid) in terminal:
                    self.server.deleted.add(sid)
                    self.server.sessions.pop(sid, None)
                    self.server.agent_runs.pop(sid, None)
                    self.server.fixture_sessions.pop(sid, None)
                    deleted.append(sid)
            state_line({"event": "bulk-delete", "count": len(deleted),
                        "ids": deleted})
            self._json(200, {"deleted_count": len(deleted)})
            return
        if not self.path.startswith("/api/v1/sessions/"):
            self._json(404, {"error": "not found"})
            return
        sid = self.path.split("/")[4].split("?")[0]
        action = "delete" if "action=delete" in self.path else "cancel"
        if env("FAKE_DELETE_FAIL") or \
           (env("FAKE_AGENT_DELETE_FAIL") and sid in self.server.agent_runs):
            self._json(500, {"error": "delete refused"})
            return
        # Only a real delete takes effect: seeded leftovers (fixture runs
        # included) are remembered as gone, so a second listing no longer
        # serves them (a cancel alone must not make a session vanish).
        if action == "delete":
            self.server.deleted.add(sid)
        if sid in self.server.sessions:
            del self.server.sessions[sid]
        if sid in self.server.agent_runs:
            del self.server.agent_runs[sid]
        if sid in self.server.fixture_sessions:
            del self.server.fixture_sessions[sid]
        state_line({"event": action, "id": sid})
        self._json(200, {"status": action + "d", "session": sid})


server = HTTPServer(("127.0.0.1", int(env("FAKE_PORT", "0"))), Handler)
server.sessions = {}
server.agent_runs = {}
# The team's stored credentials and the value the suite's own test
# credential carries (set when the suite POSTs it, read when the cred
# fixture run's transcript is served). FAKE_CRED_LEFTOVER pre-seeds one
# under the suite's fixed name, the leftover a failed pass left behind.
server.creds = {}
server.cred_value = None
if env("FAKE_CRED_LEFTOVER"):
    server.creds["66666666-6666-6666-6666-666666666666"] = {
        "id": "66666666-6666-6666-6666-666666666666", "name": CRED_NAME,
        "provider": "generic", "auth_type": "secret"}
server.logins = 0
server.deleted = set()
server.repos = []
server.fixture_attached = False
server.fixture_fired = set()
server.attach_time = 0.0
server.fixture_sessions = {}
server.fire_at = None
server.seeded_fixture = load_seeded_fixture()
server.workflow_runs = {}
print(server.server_address[1], flush=True)
server.serve_forever()
