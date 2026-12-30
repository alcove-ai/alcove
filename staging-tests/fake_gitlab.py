#!/usr/bin/env python3
"""A fake GitLab API for staging-tests/test.sh, the throwaway test project
the suite's GitLab checks publish to and read back from. Started by the
tests on its own port; the suite and the fake Bridge talk to it exactly
the way the real fixture executable and the real bridge action do, so the
CI run proves the suite's read-back and cleanup logic end to end.

Env knobs (all optional):
  FAKE_GITLAB_TOKEN   the PRIVATE-TOKEN the API demands (default
                      alcove-suite-gitlab-test-token)
  FAKE_STATE_FILE     path: one JSON line per event is appended
  FAKE_PORT           port to listen on (0 = pick one; the port is
                      printed on stdout, one line, then served)
  FAKE_GITLAB_MODE    failure injection for red cases:
                      "push-refused" (commit creation answers 400),
                      "mr-refused" (merge request creation answers 400)
  FAKE_GITLAB_SEED_LEFTOVER  set: seed one open marker merge request
                      from an earlier run plus one unrelated open merge
                      request, for the cleanup-sweep case

Endpoints (project is an opaque id; one project is enough):
  POST   /api/v4/projects/{p}/repository/commits
  GET    /api/v4/projects/{p}/repository/commits?ref_name=
  GET    /api/v4/projects/{p}/repository/branches
  DELETE /api/v4/projects/{p}/repository/branches/{b}
  POST   /api/v4/projects/{p}/merge_requests
  GET    /api/v4/projects/{p}/merge_requests?source_branch=
  PUT    /api/v4/projects/{p}/merge_requests/{iid}
  DELETE /api/v4/projects/{p}/merge_requests/{iid}

Every mutating endpoint answers 401 without the right PRIVATE-TOKEN, like
the real API. Commits, branches and merge requests live in memory only.
"""
import json
import os
import time
import uuid
from http.server import BaseHTTPRequestHandler, HTTPServer
from urllib.parse import urlparse, parse_qs, unquote


def env(name, default=""):
    return os.environ.get(name, default)


def state_line(obj):
    path = env("FAKE_STATE_FILE")
    if not path:
        return
    obj = dict(obj, t=time.time())
    with open(path, "a") as f:
        f.write(json.dumps(obj) + "\n")


class Handler(BaseHTTPRequestHandler):

    def log_message(self, *a):
        pass

    def _body(self):
        length = int(self.headers.get("Content-Length") or 0)
        return self.rfile.read(length).decode() if length else ""

    def _json(self, code, obj):
        # Compact separators: the real GitLab serves compact JSON (no
        # spaces after colons), and the suite greps compact keys.
        out = json.dumps(obj, separators=(",", ":")).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(out)))
        self.end_headers()
        self.wfile.write(out)

    def _authorized(self):
        want = "Bearer " + env("FAKE_GITLAB_TOKEN",
                               "alcove-suite-gitlab-test-token")
        want2 = env("FAKE_GITLAB_TOKEN",
                    "alcove-suite-gitlab-test-token")
        auth = self.headers.get("PRIVATE-TOKEN") or self.headers.get("Authorization")
        return auth in (want2, want)

    def _project_parts(self):
        # /api/v4/projects/{project}/... -> (project, rest-path, query).
        # The project path arrives URL-encoded (a "group/project" path
        # with its slash as %2F), the way the real API requires it; an
        # unencoded slash splits the path and the request 404s, exactly
        # like the real one.
        parts = self.path.split("?")[0].split("/")
        if len(parts) > 4 and "/" in parts[4]:
            # A raw slash in the project path split the URL into extra
            # segments, so the request is not a valid project path; the
            # real API 404s it too. The encoded form (%2F) is the only
            # accepted one.
            self._json(404, {"error": "project path must be URL-encoded"})
            return None
        project = unquote(parts[4]) if len(parts) > 4 else ""
        rest = "/".join(parts[5:])
        return project, rest, parse_qs(urlparse(self.path).query)

    def _form(self, body):
        out = {}
        if body.startswith("{"):
            try:
                return json.loads(body)
            except ValueError:
                return {}
        for k, v in parse_qs(body).items():
            out[k] = v[0]
        return out

    def do_GET(self):
        parts = self._project_parts()
        if parts is None:
            return
        project, rest, q = parts
        if rest == "repository/commits":
            ref = (q.get("ref_name") or [""])[0]
            commits = [c for c in self.server.commits
                       if not ref or c["branch"] == ref]
            self._json(200, commits)
            return
        if rest == "repository/branches":
            if env("FAKE_GITLAB_MODE") == "listings-down":
                self._json(500, {"error": "down by test"})
                return
            self._json(200, [{"name": b} for b in self.server.branches()])
            return
        if rest == "merge_requests":
            if env("FAKE_GITLAB_MODE") == "listings-down":
                self._json(500, {"error": "down by test"})
                return
            src = (q.get("source_branch") or [""])[0]
            state = (q.get("state") or [""])[0]
            mrs = [m for m in self.server.merge_requests
                   if (not src or m["source_branch"] == src)
                   and (not state or m["state"] == state)]
            self._json(200, mrs)
            return
        self._json(404, {"error": "not found: " + self.path})

    def do_POST(self):
        if not self._authorized():
            self._json(401, {"error": "unauthorized"})
            return
        parts = self._project_parts()
        if parts is None:
            return
        project, rest, q = parts
        req = self._form(self._body())
        if rest == "repository/commits":
            if env("FAKE_GITLAB_MODE") == "push-refused":
                self._json(400, {"error": "refused by test"})
                return
            branch = req.get("branch", "")
            message = req.get("commit_message", "")
            # The real API rejects an actions payload that is not a JSON
            # array; the suite's fixture sends one, so anything else is a
            # broken fixture or fake drift.
            if not isinstance(req.get("actions"), list) or not req["actions"]:
                self._json(400, {"error": "actions must be a JSON array"})
                return
            commit = {"id": uuid.uuid4().hex, "title": message,
                      "message": message, "branch": branch}
            self.server.commits.append(commit)
            state_line({"event": "commit", "branch": branch,
                        "message": message})
            self._json(201, commit)
            return
        if rest == "merge_requests":
            if env("FAKE_GITLAB_MODE") == "mr-refused":
                self._json(400, {"error": "refused by test"})
                return
            mr = {"iid": self.server.next_iid,
                  "source_branch": req.get("source_branch", ""),
                  "target_branch": req.get("target_branch", ""),
                  "title": req.get("title", ""),
                  "state": "opened"}
            self.server.next_iid += 1
            self.server.merge_requests.append(mr)
            state_line({"event": "merge-request", "source_branch":
                        mr["source_branch"], "title": mr["title"]})
            self._json(201, dict(mr, web_url="http://fake/mr/%d" % mr["iid"]))
            return
        self._json(404, {"error": "not found: " + self.path})

    def do_PUT(self):
        if not self._authorized():
            self._json(401, {"error": "unauthorized"})
            return
        parts = self._project_parts()
        if parts is None:
            return
        project, rest, q = parts
        req = self._form(self._body())
        parts = rest.split("/")
        if len(parts) == 2 and parts[0] == "merge_requests" \
                and req.get("state_event") == "close":
            for mr in self.server.merge_requests:
                if mr["iid"] == int(parts[1]):
                    mr["state"] = "closed"
                    state_line({"event": "merge-request-close", "iid": mr["iid"]})
                    self._json(200, mr)
                    return
        self._json(404, {"error": "not found: " + self.path})

    def do_DELETE(self):
        if not self._authorized():
            self._json(401, {"error": "unauthorized"})
            return
        parts = self._project_parts()
        if parts is None:
            return
        project, rest, q = parts
        parts = rest.split("/")
        if parts[0] == "repository" and parts[1] == "branches" \
                and len(parts) == 3:
            branch = parts[2]
            if env("FAKE_GITLAB_MODE") == "sweep-refused" \
                    and "leftover" in branch:
                self._json(400, {"error": "refused by test"})
                return
            before = len(self.server.commits)
            self.server.commits = [c for c in self.server.commits
                                   if c["branch"] != branch]
            state_line({"event": "branch-delete", "branch": branch,
                        "commits": before - len(self.server.commits)})
            self._json(204, {})
            return
        if parts[0] == "merge_requests" and len(parts) == 2:
            iid = int(parts[1])
            self.server.merge_requests = [m for m in self.server.merge_requests
                                          if m["iid"] != iid]
            state_line({"event": "merge-request-delete", "iid": iid})
            self._json(204, {})
            return
        self._json(404, {"error": "not found: " + self.path})


server = HTTPServer(("127.0.0.1", int(env("FAKE_PORT", "0"))), Handler)
server.commits = []
server.merge_requests = []
server.next_iid = 1
# FAKE_GITLAB_SEED_LEFTOVER seeds the sweep case: an open marker merge
# request from an earlier run, which the suite's cleanup must close, and
# an unrelated open merge request that must survive the sweep untouched.
if env("FAKE_GITLAB_SEED_LEFTOVER"):
    server.merge_requests.append({"iid": 1, "source_branch":
        "alcove-suite-gitlab-leftover", "target_branch": "main",
        "title": "ALCOVE-SUITE-WORKFLOW-FIXTURE draft merge request",
        "state": "opened"})
    server.merge_requests.append({"iid": 2, "source_branch": "unrelated",
        "target_branch": "main", "title": "an unrelated merge request",
        "state": "opened"})
    server.next_iid = 3
server.branches = lambda: sorted({c["branch"] for c in server.commits})
# FAKE_GITLAB_SEED_BRANCH seeds the canary's branch sweep: one commit on
# a marker-prefixed branch from an earlier cut-off run, which the
# canary's leftover sweep must delete (the staging suite never sweeps
# branches; its cut-off runs' branches outlive harmlessly).
if env("FAKE_GITLAB_SEED_BRANCH"):
    server.commits.append({"branch": "alcove-suite-gitlab-leftover",
                           "message": "ALCOVE-SUITE-GITLAB-FIXTURE leftover"})
print(server.server_address[1], flush=True)
server.serve_forever()
