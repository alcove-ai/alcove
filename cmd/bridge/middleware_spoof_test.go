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

package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/alcove-ai/alcove/internal/auth"
)

// spoofProbe records the identity headers a handler actually saw.
type spoofProbe struct {
	mu   sync.Mutex
	seen map[string]string
}

func (p *spoofProbe) handler(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seen = map[string]string{}
	for _, h := range []string{
		"X-Alcove-User",
		"X-Alcove-Admin",
		"X-Alcove-Team-ID",
		"X-Alcove-Auth-Error",
		"X-Alcove-Auth-Error-Message",
	} {
		p.seen[h] = r.Header.Get(h)
	}
	w.WriteHeader(http.StatusOK)
}

func (p *spoofProbe) lastSeen(t *testing.T) map[string]string {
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

// rhIdentityHeaderFor builds a base64 X-RH-Identity header whose associate
// resolves to the given email (username) via the email fallback lookup.
func rhIdentityHeaderFor(email string) string {
	payload := map[string]any{
		"identity": map[string]any{
			"type":      "Associate",
			"auth_type": "saml-auth",
			"associate": map[string]any{
				"rhatUUID":  "uuid-" + email,
				"email":     email,
				"givenName": "Spoof",
				"surname":   "Test",
			},
		},
	}
	b, _ := json.Marshal(payload)
	return base64.StdEncoding.EncodeToString(b)
}

// TestAuthMiddlewareIdentityHeaderSpoofing drives the real AuthMiddleware
// in all three sign-in modes against a real database. In every mode a
// signed-in non-admin who sends X-Alcove-Admin: true must still get 403 on
// the users endpoints, a spoofed X-Alcove-User or X-Alcove-Team-ID must be
// ignored in favor of the authenticated identity, and a real admin must
// keep working.
//
// These tests run against a real PostgreSQL (ALCOVE_TEST_DATABASE_URL).
func TestAuthMiddlewareIdentityHeaderSpoofing(t *testing.T) {
	store, db := setupAdminResetDB(t)
	ctx := context.Background()

	if err := store.CreateUser(ctx, "spoof-admin", "admin-password-123", true); err != nil {
		t.Fatalf("creating admin user: %v", err)
	}
	if err := store.CreateUser(ctx, "spoof-user", "user-password-123", false); err != nil {
		t.Fatalf("creating normal user: %v", err)
	}

	personalTeamID := func(t *testing.T, username string) string {
		t.Helper()
		var id string
		err := db.QueryRow(context.Background(), `
			SELECT t.id FROM teams t
			JOIN team_members tm ON t.id = tm.team_id
			WHERE tm.username = $1 AND t.is_personal = true`, username).Scan(&id)
		if err != nil {
			t.Fatalf("reading personal team of %s: %v", username, err)
		}
		return id
	}

	api := auth.NewUserAPI(store)
	probe := &spoofProbe{}

	// serve wires a store through the real middleware with the users
	// endpoints and the probe mounted.
	serve := func(store auth.Authenticator, mgr auth.UserManager) *httptest.Server {
		mux := http.NewServeMux()
		mux.HandleFunc("/api/v1/users", api.HandleUsers)
		mux.HandleFunc("/api/v1/probe", probe.handler)
		srv := httptest.NewServer(auth.AuthMiddleware(store, mgr, db)(mux))
		t.Cleanup(srv.Close)
		return srv
	}

	// do sends one request with the given auth headers and returns the
	// status code.
	do := func(t *testing.T, srv *httptest.Server, method, path string, headers map[string]string) int {
		t.Helper()
		var body io.Reader
		if method == http.MethodPost {
			body = strings.NewReader(`{"username":"created-user","password":"password-123"}`)
		}
		req, err := http.NewRequest(method, srv.URL+path, body)
		if err != nil {
			t.Fatalf("building request: %v", err)
		}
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

	// checkSpoof runs the spoof expectations for one mode: 403 on the users
	// endpoints for the normal user, own identity on the probe, 200 for the
	// real admin. adminTeam is the admin's personal team, used as the
	// spoofed team ID.
	checkSpoof := func(t *testing.T, srv *httptest.Server, signAsUser, signAsAdmin map[string]string, normalUser string) {
		t.Helper()

		spoofAdmin := map[string]string{"X-Alcove-Admin": "true"}
		for k, v := range signAsUser {
			spoofAdmin[k] = v
		}
		if code := do(t, srv, http.MethodGet, "/api/v1/users", spoofAdmin); code != http.StatusForbidden {
			t.Errorf("GET /api/v1/users as normal user with spoofed admin header: got %d, want 403", code)
		}
		if code := do(t, srv, http.MethodPost, "/api/v1/users", spoofAdmin); code != http.StatusForbidden {
			t.Errorf("POST /api/v1/users as normal user with spoofed admin header: got %d, want 403", code)
		}

		// Spoofed user and team ID are ignored; the handler sees the
		// authenticated user's own identity.
		adminTeam := personalTeamID(t, "spoof-admin")
		ownTeam := personalTeamID(t, normalUser)
		spoofIdentity := map[string]string{
			"X-Alcove-User":    "spoof-admin",
			"X-Alcove-Team-ID": adminTeam,
		}
		for k, v := range signAsUser {
			spoofIdentity[k] = v
		}
		if code := do(t, srv, http.MethodGet, "/api/v1/probe", spoofIdentity); code != http.StatusOK {
			t.Fatalf("GET /api/v1/probe: got %d, want 200", code)
		}
		seen := probe.lastSeen(t)
		if got := seen["X-Alcove-User"]; got != normalUser {
			t.Errorf("X-Alcove-User = %q, want %q (the authenticated user)", got, normalUser)
		}
		if got := seen["X-Alcove-Admin"]; got != "" {
			t.Errorf("X-Alcove-Admin = %q, want empty (user is not an admin)", got)
		}
		if got := seen["X-Alcove-Team-ID"]; got != ownTeam {
			t.Errorf("X-Alcove-Team-ID = %q, want the user's own team %q", got, ownTeam)
		}
		if got := seen["X-Alcove-Auth-Error"]; got != "" {
			t.Errorf("X-Alcove-Auth-Error = %q, want empty", got)
		}

		// A real admin still works.
		adminHeaders := map[string]string{"X-Alcove-Admin": "true"}
		for k, v := range signAsAdmin {
			adminHeaders[k] = v
		}
		if code := do(t, srv, http.MethodGet, "/api/v1/users", adminHeaders); code != http.StatusOK {
			t.Errorf("GET /api/v1/users as real admin: got %d, want 200", code)
		}
	}

	// Token mode: session tokens issued by the postgres backend.
	t.Run("token", func(t *testing.T) {
		srv := serve(store, store)

		userToken, err := store.Authenticate("spoof-user", "user-password-123")
		if err != nil {
			t.Fatalf("signing in as normal user: %v", err)
		}
		adminToken, err := store.Authenticate("spoof-admin", "admin-password-123")
		if err != nil {
			t.Fatalf("signing in as admin: %v", err)
		}

		checkSpoof(t, srv,
			map[string]string{"Authorization": "Bearer " + userToken},
			map[string]string{"Authorization": "Bearer " + adminToken},
			"spoof-user")
	})

	// rh-identity mode: the trusted X-RH-Identity header from Turnpike.
	t.Run("rh-identity", func(t *testing.T) {
		rhStore := auth.NewRHIdentityStore(db)
		srv := serve(rhStore, rhStore)

		// seedSSOUserWithTeam inserts an rh-identity-provisioned user with
		// their personal team, and removes both on cleanup.
		seedSSOUserWithTeam := func(username, teamID string, isAdmin bool) {
			if _, err := db.Exec(ctx,
				`INSERT INTO auth_users (username, password, is_admin, auth_source, created_at, updated_at)
				 VALUES ($1, NULL, $2, 'rh-identity', NOW(), NOW())`, username, isAdmin); err != nil {
				t.Fatalf("seeding SSO user %s: %v", username, err)
			}
			if _, err := db.Exec(ctx,
				`INSERT INTO teams (id, name, is_personal, created_at) VALUES ($1, $2, true, NOW())`,
				teamID, username+"'s workspace"); err != nil {
				t.Fatalf("seeding personal team for %s: %v", username, err)
			}
			if _, err := db.Exec(ctx,
				`INSERT INTO team_members (team_id, username) VALUES ($1, $2)`, teamID, username); err != nil {
				t.Fatalf("seeding team membership for %s: %v", username, err)
			}
			t.Cleanup(func() {
				_, _ = db.Exec(ctx, `DELETE FROM team_members WHERE team_id = $1`, teamID)
				_, _ = db.Exec(ctx, `DELETE FROM teams WHERE id = $1`, teamID)
				_, _ = db.Exec(ctx, `DELETE FROM auth_users WHERE username = $1`, username)
			})
		}

		seedSSOUserWithTeam("spoof-sso-user@example.com", "00000000-0000-0000-0000-000000000001", false)
		seedSSOUserWithTeam("spoof-sso-admin@example.com", "00000000-0000-0000-0000-000000000002", true)

		checkSpoof(t, srv,
			map[string]string{"X-RH-Identity": rhIdentityHeaderFor("spoof-sso-user@example.com")},
			map[string]string{"X-RH-Identity": rhIdentityHeaderFor("spoof-sso-admin@example.com")},
			"spoof-sso-user@example.com")
	})

	// openshift-oauth mode: the X-Forwarded-User header from OAuth Proxy.
	t.Run("openshift-oauth", func(t *testing.T) {
		oauthStore := auth.NewOpenShiftOAuthStore(db)
		srv := serve(oauthStore, oauthStore)

		checkSpoof(t, srv,
			map[string]string{"X-Forwarded-User": "spoof-user"},
			map[string]string{"X-Forwarded-User": "spoof-admin"},
			"spoof-user")
	})
}
