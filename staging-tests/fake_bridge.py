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
  FAKE_LEFTOVERS       JSON list of pre-seeded leftover sessions
  FAKE_STATE_FILE      path: the fake appends one JSON line per event
                       (login-ok, created <id>, delete <id>, cancel <id>)
                       so the tests can assert what the suite actually did.
"""
import json
import os
import uuid
from http.server import BaseHTTPRequestHandler, HTTPServer


def env(name, default=""):
    return os.environ.get(name, default)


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

    def do_GET(self):
        if self.path == "/api/v1/health":
            self._json(200, json.loads(env("FAKE_HEALTH",
                '{"status":"healthy","runtime":"kubernetes","db":true,"version":"9.9.9"}')))
            return
        if self.path.startswith("/api/v1/sessions?"):
            # The list the suite sees: the seeded leftovers (minus any the
            # suite already deleted, like a real Bridge) plus every session
            # created during the run.
            seeded = [s for s in json.loads(env("FAKE_LEFTOVERS", "[]"))
                      if s["id"] not in self.server.deleted]
            sessions = seeded + list(self.server.sessions.values())
            self._json(200, {"sessions": sessions, "count": len(sessions),
                             "total": len(sessions), "page": 1, "per_page": 100,
                             "pages": 1})
            return
        if self.path.startswith("/api/v1/sessions/"):
            sid = self.path.split("/")[4].split("?")[0]
            self._json(200, self.session_detail(sid))
            return
        self._json(404, {"error": "not found: " + self.path})

    def session_detail(self, sid):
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
        host = "drill-alcove-task-%s-abcde" % sess["task_id"]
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
        self._json(404, {"error": "not found"})

    def do_DELETE(self):
        if not self.path.startswith("/api/v1/sessions/"):
            self._json(404, {"error": "not found"})
            return
        sid = self.path.split("/")[4].split("?")[0]
        action = "delete" if "action=delete" in self.path else "cancel"
        if env("FAKE_DELETE_FAIL"):
            self._json(500, {"error": "delete refused"})
            return
        # Only a real delete takes effect: seeded leftovers are remembered as
        # gone, so a second listing no longer serves them (a cancel alone
        # must not make a session vanish from the list).
        if action == "delete":
            self.server.deleted.add(sid)
        if sid in self.server.sessions:
            del self.server.sessions[sid]
        state_line({"event": action, "id": sid})
        self._json(200, {"status": action + "d", "session": sid})


server = HTTPServer(("127.0.0.1", int(env("FAKE_PORT", "0"))), Handler)
server.sessions = {}
server.deleted = set()
print(server.server_address[1], flush=True)
server.serve_forever()
