// Copyright 2026 Brian Bouterse
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package auth

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// identityProbe records the identity headers a handler actually saw.
type identityProbe struct {
	mu   sync.Mutex
	seen map[string]string
}

func (p *identityProbe) handler(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seen = map[string]string{}
	for _, h := range []string{
		"X-Alcove-User",
		"X-Alcove-Admin",
		"X-Alcove-Team",
		"X-Alcove-Team-ID",
		"X-Alcove-Auth-Error",
		"X-Alcove-Auth-Error-Message",
	} {
		p.seen[h] = r.Header.Get(h)
	}
	w.WriteHeader(http.StatusOK)
}

// lastSeen returns a copy of the most recently observed headers.
func (p *identityProbe) lastSeen(t *testing.T) map[string]string {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.seen == nil {
		t.Fatal("probe handler was never called")
	}
	out := make(map[string]string, len(p.seen))
	for k, v := range p.seen {
		out[k] = v
	}
	return out
}

// newMiddlewareTestServer starts a server wired through the real
// AuthMiddleware (token mode, memory store, no database) with the users
// endpoints and a probe mounted, and signs every user in.
func newMiddlewareTestServer(t *testing.T, users map[string]bool) (*httptest.Server, map[string]string, *identityProbe) {
	t.Helper()

	hash, err := HashPassword("password-123")
	if err != nil {
		t.Fatalf("hashing test password: %v", err)
	}
	storeUsers := make(map[string]string, len(users))
	for name := range users {
		storeUsers[name] = hash
	}
	store := NewMemoryStore(storeUsers)
	mgr := newFakeUserManager(users)

	probe := &identityProbe{}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/users", NewUserAPI(mgr).HandleUsers)
	mux.HandleFunc("/api/v1/probe", probe.handler)

	tokens := make(map[string]string, len(users))
	for name := range users {
		token, err := store.Authenticate(name, "password-123")
		if err != nil {
			t.Fatalf("signing in %s: %v", name, err)
		}
		tokens[name] = token
	}

	srv := httptest.NewServer(AuthMiddleware(store, mgr)(mux))
	t.Cleanup(srv.Close)
	return srv, tokens, probe
}

// doServerRequest sends a request to the test server with the given bearer
// token and extra headers, and returns the response status code.
func doServerRequest(t *testing.T, srv *httptest.Server, method, path, token string, headers map[string]string) int {
	t.Helper()

	req, err := http.NewRequest(method, srv.URL+path, nil)
	if err != nil {
		t.Fatalf("building request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

// spoofHeaders is the identity-header set a non-admin caller sends while
// trying to look like someone else.
var spoofHeaders = map[string]string{
	"X-Alcove-User":               "root",
	"X-Alcove-Admin":              "true",
	"X-Alcove-Team-ID":            "someone-elses-team",
	"X-Alcove-Auth-Error":         "caller-sent-error",
	"X-Alcove-Auth-Error-Message": "caller-sent-error-message",
}

// TestAuthMiddleware_TokenMode_SpoofedAdminRejected signs in as a normal
// user, sends X-Alcove-Admin: true, and expects the users endpoints to
// answer 403 anyway. A real admin still gets 200.
func TestAuthMiddleware_TokenMode_SpoofedAdminRejected(t *testing.T) {
	srv, tokens, _ := newMiddlewareTestServer(t, map[string]bool{
		"root":  true,
		"alice": false,
	})

	spoof := map[string]string{"X-Alcove-Admin": "true"}

	if code := doServerRequest(t, srv, http.MethodGet, "/api/v1/users", tokens["alice"], spoof); code != http.StatusForbidden {
		t.Errorf("GET /api/v1/users as normal user with spoofed admin header: got %d, want 403", code)
	}
	if code := doServerRequest(t, srv, http.MethodPost, "/api/v1/users", tokens["alice"], spoof); code != http.StatusForbidden {
		t.Errorf("POST /api/v1/users as normal user with spoofed admin header: got %d, want 403", code)
	}

	// A real admin works with or without the header.
	for name, headers := range map[string]map[string]string{
		"root-plain":  nil,
		"root-header": {"X-Alcove-Admin": "true"},
	} {
		if code := doServerRequest(t, srv, http.MethodGet, "/api/v1/users", tokens["root"], headers); code != http.StatusOK {
			t.Errorf("GET /api/v1/users as real admin (%s): got %d, want 200", name, code)
		}
	}
}

// TestAuthMiddleware_TokenMode_SpoofedIdentityIgnored signs in as a normal
// user, sends another user's X-Alcove-User and X-Alcove-Team-ID plus
// caller-made auth-error headers, and expects the handler to see only the
// authenticated user's own identity: no admin flag, no team (there is no
// database to resolve one), and no auth-error context.
func TestAuthMiddleware_TokenMode_SpoofedIdentityIgnored(t *testing.T) {
	srv, tokens, probe := newMiddlewareTestServer(t, map[string]bool{"alice": false})

	if code := doServerRequest(t, srv, http.MethodGet, "/api/v1/probe", tokens["alice"], spoofHeaders); code != http.StatusOK {
		t.Fatalf("GET /api/v1/probe: got %d, want 200", code)
	}

	seen := probe.lastSeen(t)
	if got := seen["X-Alcove-User"]; got != "alice" {
		t.Errorf("X-Alcove-User = %q, want %q (the authenticated user)", got, "alice")
	}
	if got := seen["X-Alcove-Admin"]; got != "" {
		t.Errorf("X-Alcove-Admin = %q, want empty (user is not an admin)", got)
	}
	if got := seen["X-Alcove-Team-ID"]; got != "" {
		t.Errorf("X-Alcove-Team-ID = %q, want empty (no team was resolved)", got)
	}
	if got := seen["X-Alcove-Auth-Error"]; got != "" {
		t.Errorf("X-Alcove-Auth-Error = %q, want empty", got)
	}
	if got := seen["X-Alcove-Auth-Error-Message"]; got != "" {
		t.Errorf("X-Alcove-Auth-Error-Message = %q, want empty", got)
	}
}

// TestAuthMiddleware_TokenMode_TeamHeaderKept makes sure the middleware did
// not overreach: X-Alcove-Team is real client input and survives to the
// handler even though every other X-Alcove identity header is stripped.
func TestAuthMiddleware_TokenMode_TeamHeaderKept(t *testing.T) {
	srv, tokens, probe := newMiddlewareTestServer(t, map[string]bool{"alice": false})

	req, err := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/probe", nil)
	if err != nil {
		t.Fatalf("building request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+tokens["alice"])
	req.Header.Set("X-Alcove-Team", "some-team")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("GET /api/v1/probe: %v", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/probe: got %d, want 200", resp.StatusCode)
	}
	if got := probe.lastSeen(t)["X-Alcove-Team"]; got != "some-team" {
		t.Errorf("X-Alcove-Team = %q, want %q (real client input is kept)", got, "some-team")
	}
}

