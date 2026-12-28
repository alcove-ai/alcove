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
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fakeUserManager is an in-memory UserManager for handler tests.
type fakeUserManager struct {
	users     map[string]bool // username -> is admin
	deleted   []string
	deleteErr error // returned by DeleteUser when set
}

func newFakeUserManager(users map[string]bool) *fakeUserManager {
	return &fakeUserManager{users: users}
}

func (f *fakeUserManager) CreateUser(_ context.Context, username, _ string, isAdmin bool) error {
	if _, ok := f.users[username]; ok {
		return errFakeExists
	}
	f.users[username] = isAdmin
	return nil
}

func (f *fakeUserManager) DeleteUser(_ context.Context, username string) error {
	if f.deleteErr != nil {
		return f.deleteErr
	}
	if _, ok := f.users[username]; !ok {
		return errFakeMissing
	}
	delete(f.users, username)
	f.deleted = append(f.deleted, username)
	return nil
}

func (f *fakeUserManager) ListUsers(_ context.Context) ([]UserInfo, error) {
	var out []UserInfo
	for username, isAdmin := range f.users {
		out = append(out, UserInfo{Username: username, IsAdmin: isAdmin, CreatedAt: time.Now()})
	}
	return out, nil
}

func (f *fakeUserManager) ChangePassword(_ context.Context, _ string, _ string) error { return nil }

func (f *fakeUserManager) SetAdmin(_ context.Context, username string, isAdmin bool) error {
	if _, ok := f.users[username]; !ok {
		return errFakeMissing
	}
	f.users[username] = isAdmin
	return nil
}

func (f *fakeUserManager) IsAdmin(_ context.Context, username string) (bool, error) {
	isAdmin, ok := f.users[username]
	return ok && isAdmin, nil
}

func (f *fakeUserManager) UserExists(_ context.Context, username string) (bool, error) {
	_, ok := f.users[username]
	return ok, nil
}

func (f *fakeUserManager) VerifyUserPassword(_ context.Context, _ string, _ string) (bool, error) {
	return true, nil
}

var (
	errFakeExists  = &fakeError{"user exists"}
	errFakeMissing = &fakeError{"user not found"}
)

type fakeError struct{ msg string }

func (e *fakeError) Error() string { return e.msg }

// fakeOverview is a UserOverviewStore with canned data.
type fakeOverview struct{}

func (fakeOverview) UserOwned(_ context.Context, username string) (*UserOwnedOverview, error) {
	return &UserOwnedOverview{
		Username: username,
		Sessions: []OwnedSession{{ID: "sess-1", TeamID: "team-1"}},
		Teams:    []OwnedTeam{{ID: "team-1", Name: "team-one"}},
	}, nil
}

// fakeTokens is a UserTokenStore that hands out canned tokens.
type fakeTokens struct {
	createdFor string
	createdAs  string
}

func (f *fakeTokens) CreatePersonalAPIToken(_ context.Context, username, name string) (*CreatePersonalAPITokenResponse, error) {
	f.createdFor = username
	f.createdAs = name
	return &CreatePersonalAPITokenResponse{
		PersonalAPIToken: PersonalAPIToken{ID: "tok-1", Username: username, Name: name},
		Token:            "apat_fake",
	}, nil
}

func (f *fakeTokens) ListPersonalAPITokens(_ context.Context, _ string) ([]PersonalAPIToken, error) {
	return nil, nil
}

// newTestUserAPI wires a UserAPI backed by the fakes.
func newTestUserAPI(users map[string]bool, tokens *fakeTokens) *UserAPI {
	return NewUserAPIWithStores(newFakeUserManager(users), fakeOverview{}, tokens)
}

func doUserRequest(t *testing.T, api *UserAPI, method, path, body string, admin bool, selfUser string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if admin {
		req.Header.Set("X-Alcove-Admin", "true")
	} else {
		req.Header.Set("X-Alcove-Admin", "false")
	}
	req.Header.Set("X-Alcove-User", selfUser)
	rec := httptest.NewRecorder()
	if strings.HasPrefix(path, "/api/v1/users/") {
		api.HandleUserByID(rec, req)
	} else {
		api.HandleUsers(rec, req)
	}
	return rec
}

func TestUserAPIRequiresAdmin(t *testing.T) {
	api := newTestUserAPI(map[string]bool{"admin": true, "alice": false}, &fakeTokens{})
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/users"},
		{http.MethodPost, "/api/v1/users"},
		{http.MethodGet, "/api/v1/users/alice/overview"},
		{http.MethodDelete, "/api/v1/users/alice"},
		{http.MethodPost, "/api/v1/users/alice/tokens"},
	} {
		rec := doUserRequest(t, api, tc.method, tc.path, "", false, "alice")
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s %s as non-admin: want 403, got %d", tc.method, tc.path, rec.Code)
		}
	}
}

func TestUserAPIDeleteGuards(t *testing.T) {
	// Two admins plus a plain user.
	api := newTestUserAPI(map[string]bool{"admin-a": true, "admin-b": true, "alice": false}, &fakeTokens{})

	// Self-deletion is refused.
	rec := doUserRequest(t, api, http.MethodDelete, "/api/v1/users/admin-a", "", true, "admin-a")
	if rec.Code != http.StatusBadRequest {
		t.Errorf("self-delete: want 400, got %d", rec.Code)
	}

	// Deleting one of two admins is fine.
	rec = doUserRequest(t, api, http.MethodDelete, "/api/v1/users/admin-b", "", true, "admin-a")
	if rec.Code != http.StatusOK {
		t.Errorf("delete non-last admin: want 200, got %d (%s)", rec.Code, rec.Body.String())
	}

	// Deleting the last admin is refused (actor is a second admin so the
	// self-delete guard does not fire first).
	api2 := newTestUserAPI(map[string]bool{"admin-a": true, "alice": false}, &fakeTokens{})
	rec = doUserRequest(t, api2, http.MethodDelete, "/api/v1/users/admin-a", "", true, "admin-b")
	if rec.Code != http.StatusConflict {
		t.Errorf("delete last admin: want 409, got %d (%s)", rec.Code, rec.Body.String())
	}
}

func TestUserAPIDeleteRefusesRunningRun(t *testing.T) {
	mgr := newFakeUserManager(map[string]bool{"admin-a": true, "alice": false})
	mgr.deleteErr = fmt.Errorf("%w: session sess-42 is still running", ErrRunningRun)
	api := NewUserAPIWithStores(mgr, fakeOverview{}, &fakeTokens{})

	rec := doUserRequest(t, api, http.MethodDelete, "/api/v1/users/alice", "", true, "admin-a")
	if rec.Code != http.StatusConflict {
		t.Errorf("delete with running run: want 409, got %d (%s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "sess-42") {
		t.Errorf("refusal does not name the run: %s", rec.Body.String())
	}

	// The user must still be there: the refusal did not delete anything.
	if _, ok := mgr.users["alice"]; !ok {
		t.Error("user was deleted despite the running-run refusal")
	}
}

func TestUserAPIAdminDemoteGuard(t *testing.T) {
	// One admin, one plain user, actor is the admin.
	api := newTestUserAPI(map[string]bool{"admin-a": true, "alice": false}, &fakeTokens{})

	// Self-demotion is refused.
	rec := doUserRequest(t, api, http.MethodPut, "/api/v1/users/admin-a/admin", `{"is_admin":false}`, true, "admin-a")
	if rec.Code != http.StatusBadRequest {
		t.Errorf("self-demote: want 400, got %d", rec.Code)
	}

	// Demoting the last admin as another admin is refused... but there is
	// only one admin here, so make the actor a second admin first.
	api2 := newTestUserAPI(map[string]bool{"admin-a": true, "admin-b": true, "alice": false}, &fakeTokens{})
	rec = doUserRequest(t, api2, http.MethodPut, "/api/v1/users/admin-a/admin", `{"is_admin":false}`, true, "admin-b")
	if rec.Code != http.StatusOK {
		t.Errorf("demote one of two admins: want 200, got %d (%s)", rec.Code, rec.Body.String())
	}

	// Now admin-b is the last admin; demoting it is refused.
	rec = doUserRequest(t, api2, http.MethodPut, "/api/v1/users/admin-b/admin", `{"is_admin":false}`, true, "admin-a")
	if rec.Code != http.StatusConflict {
		t.Errorf("demote last admin: want 409, got %d (%s)", rec.Code, rec.Body.String())
	}
}

func TestUserAPIOverview(t *testing.T) {
	api := newTestUserAPI(map[string]bool{"admin-a": true, "alice": false}, &fakeTokens{})
	rec := doUserRequest(t, api, http.MethodGet, "/api/v1/users/alice/overview", "", true, "admin-a")
	if rec.Code != http.StatusOK {
		t.Fatalf("overview: want 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	var got UserOwnedOverview
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decoding overview: %v", err)
	}
	if got.Username != "alice" || len(got.Sessions) != 1 || len(got.Teams) != 1 {
		t.Errorf("overview content mismatch: %+v", got)
	}

	// Without an overview store the endpoint reports not implemented.
	bare := NewUserAPI(newFakeUserManager(map[string]bool{"admin-a": true}))
	rec = doUserRequest(t, bare, http.MethodGet, "/api/v1/users/alice/overview", "", true, "admin-a")
	if rec.Code != http.StatusNotImplemented {
		t.Errorf("overview without store: want 501, got %d", rec.Code)
	}

	// A user that does not exist must 404, not report empty ownership.
	rec = doUserRequest(t, api, http.MethodGet, "/api/v1/users/nobody/overview", "", true, "admin-a")
	if rec.Code != http.StatusNotFound {
		t.Errorf("overview of missing user: want 404, got %d (%s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "user not found") {
		t.Errorf("overview of missing user: body does not name the problem: %s", rec.Body.String())
	}
}

func TestUserAPITokenMinting(t *testing.T) {
	tokens := &fakeTokens{}
	api := newTestUserAPI(map[string]bool{"admin-a": true, "alice": false}, tokens)

	rec := doUserRequest(t, api, http.MethodPost, "/api/v1/users/alice/tokens", `{"name":"check"}`, true, "admin-a")
	if rec.Code != http.StatusCreated {
		t.Fatalf("mint token: want 201, got %d (%s)", rec.Code, rec.Body.String())
	}
	var got CreatePersonalAPITokenResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decoding token response: %v", err)
	}
	if got.Token != "apat_fake" || got.Username != "alice" || got.Name != "check" {
		t.Errorf("token response mismatch: %+v", got)
	}
	if tokens.createdFor != "alice" || tokens.createdAs != "check" {
		t.Errorf("token minted for %q named %q, want alice/check", tokens.createdFor, tokens.createdAs)
	}

	// A blank name is refused.
	rec = doUserRequest(t, api, http.MethodPost, "/api/v1/users/alice/tokens", `{"name":"  "}`, true, "admin-a")
	if rec.Code != http.StatusBadRequest {
		t.Errorf("blank token name: want 400, got %d", rec.Code)
	}

	// Without a token store the endpoint reports not implemented.
	bare := NewUserAPI(newFakeUserManager(map[string]bool{"admin-a": true}))
	rec = doUserRequest(t, bare, http.MethodPost, "/api/v1/users/alice/tokens", `{"name":"check"}`, true, "admin-a")
	if rec.Code != http.StatusNotImplemented {
		t.Errorf("mint without store: want 501, got %d", rec.Code)
	}
}
