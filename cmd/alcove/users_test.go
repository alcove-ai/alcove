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
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// fakeBridge is a tiny Bridge stand-in for users command tests. It records
// requests and answers with canned responses.
type fakeBridge struct {
	mu                  chan struct{}
	server              *httptest.Server
	requests            []string
	bodies              map[string]string
	meUser              string
	overviewUnsupported bool
}

func newFakeBridge(t *testing.T, meUser string) *fakeBridge {
	t.Helper()
	f := &fakeBridge{
		mu:     make(chan struct{}, 1),
		bodies: map[string]string{},
		meUser: meUser,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/users", func(w http.ResponseWriter, r *http.Request) {
		f.record(r)
		switch r.Method {
		case http.MethodGet:
			fmt.Fprint(w, `{"users":[{"username":"admin-a","is_admin":true,"created_at":"2026-01-01T00:00:00Z","session_count":0},{"username":"bob","is_admin":false,"created_at":"2026-01-02T00:00:00Z","session_count":2}],"count":2}`)
		case http.MethodPost:
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"username":"bob","created":"true"}`)
		}
	})
	mux.HandleFunc("/api/v1/users/", func(w http.ResponseWriter, r *http.Request) {
		f.record(r)
		switch {
		case strings.HasSuffix(r.URL.Path, "/tokens") && r.Method == http.MethodPost:
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"id":"tok-1","username":"bob","name":"bob","token":"apat_fake_token"}`)
		case strings.HasSuffix(r.URL.Path, "/overview"):
			if f.overviewUnsupported {
				w.WriteHeader(http.StatusNotImplemented)
				fmt.Fprint(w, `{"error":"user overview not supported by this auth backend"}`)
				return
			}
			fmt.Fprint(w, `{"username":"bob","sessions":[{"id":"s1","team_id":"t1","started_at":"2026-01-02T00:00:00Z"}],"schedules":[],"tokens":[{"id":"tok-1","name":"used-token","created_at":"2026-01-01T00:00:00Z","last_accessed_at":"2026-12-20T13:14:15Z"},{"id":"tok-2","name":"fresh-token","created_at":"2026-01-03T00:00:00Z","last_accessed_at":null}],"teams":[{"id":"t1","name":"team-one","is_personal":false}]}`)
		case strings.HasSuffix(r.URL.Path, "/password"):
			fmt.Fprint(w, `{"updated":true}`)
		case strings.HasSuffix(r.URL.Path, "/admin"):
			fmt.Fprint(w, `{"updated":true}`)
		case r.Method == http.MethodDelete:
			fmt.Fprint(w, `{"deleted":true}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	mux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		f.record(r)
		fmt.Fprintf(w, `{"username":%q,"is_admin":true,"auth_backend":"postgres"}`, f.meUser)
	})
	f.server = httptest.NewServer(mux)
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeBridge) record(r *http.Request) {
	f.mu <- struct{}{}
	body, _ := io.ReadAll(r.Body)
	f.bodies[r.Method+" "+r.URL.Path] = string(body)
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	<-f.mu
}

func (f *fakeBridge) seen(needle string) bool {
	f.mu <- struct{}{}
	defer func() { <-f.mu }()
	for _, r := range f.requests {
		if strings.Contains(r, needle) {
			return true
		}
	}
	return false
}

func (f *fakeBridge) bodyFor(needle string) string {
	f.mu <- struct{}{}
	defer func() { <-f.mu }()
	return f.bodies[needle]
}

// runWithFakeBridge points a users subcommand at the fake Bridge and runs it.
func runWithFakeBridge(t *testing.T, f *fakeBridge, cmd *cobra.Command, args ...string) error {
	t.Helper()
	t.Setenv("ALCOVE_SERVER", f.server.URL)
	t.Setenv("ALCOVE_OUTPUT", "json")
	return cmd.RunE(cmd, args)
}

func TestGenerateSecret(t *testing.T) {
	a, err := generateSecret(24)
	if err != nil {
		t.Fatal(err)
	}
	b, err := generateSecret(24)
	if err != nil {
		t.Fatal(err)
	}
	if len(a) != 32 { // 24 bytes, base64 raw: ceil(24*4/3)
		t.Errorf("want 32 chars, got %d (%q)", len(a), a)
	}
	if a == b {
		t.Errorf("two generated secrets must differ")
	}
	for _, c := range a {
		if !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_", c) {
			t.Errorf("unexpected character %q in secret", c)
		}
	}
}

func TestWriteSecretFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secret")
	if err := writeSecret(path, "s3cret"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("want 0600 permissions, got %v", info.Mode().Perm())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(data)) != "s3cret" {
		t.Errorf("secret file content mismatch: %q", string(data))
	}
}

func TestUsersCreateWritesSecretsOnlyToFiles(t *testing.T) {
	f := newFakeBridge(t, "admin-a")
	dir := t.TempDir()
	passwordFile := filepath.Join(dir, "password")
	tokenFile := filepath.Join(dir, "token")

	cmd := newUsersCreateCmd()
	if err := cmd.Flags().Set("password-out", passwordFile); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Flags().Set("token-out", tokenFile); err != nil {
		t.Fatal(err)
	}
	if err := runWithFakeBridge(t, f, cmd, "bob"); err != nil {
		t.Fatal(err)
	}

	// The request carried the generated password...
	createBody := f.bodyFor("POST /api/v1/users")
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
		IsAdmin  bool   `json:"is_admin"`
	}
	if err := json.Unmarshal([]byte(createBody), &req); err != nil {
		t.Fatalf("create body not JSON: %v", err)
	}
	if req.Username != "bob" || len(req.Password) < 8 {
		t.Errorf("create body mismatch: %+v", req)
	}
	// ...and the token request carried the token name.
	if !strings.Contains(f.bodyFor("POST /api/v1/users/bob/tokens"), `"name":"bob"`) {
		t.Errorf("token mint body mismatch: %q", f.bodyFor("POST /api/v1/users/bob/tokens"))
	}

	// The password and token each landed in their file, 0600.
	for path, want := range map[string]string{passwordFile: req.Password, tokenFile: "apat_fake_token"} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("%s: want 0600, got %v", path, info.Mode().Perm())
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(string(data)) != want {
			t.Errorf("%s: content mismatch", path)
		}
	}
}

func TestUsersCreateRequiresPasswordOut(t *testing.T) {
	f := newFakeBridge(t, "admin-a")
	cmd := newUsersCreateCmd()
	if err := runWithFakeBridge(t, f, cmd, "bob"); err == nil {
		t.Fatal("create without --password-out must fail")
	}
	if f.seen("POST /api/v1/users") {
		t.Error("no request may be made without --password-out")
	}
}

func TestUsersDeleteGuardsAndConfirm(t *testing.T) {
	f := newFakeBridge(t, "admin-a")

	// Without --confirm: shows the overview, does not delete.
	cmd := newUsersDeleteCmd()
	if err := runWithFakeBridge(t, f, cmd, "bob"); err != nil {
		t.Fatal(err)
	}
	if f.seen("DELETE /api/v1/users/bob") {
		t.Error("delete without --confirm must not reach the Bridge")
	}

	// With --confirm: deletes.
	cmd = newUsersDeleteCmd()
	if err := cmd.Flags().Set("confirm", "true"); err != nil {
		t.Fatal(err)
	}
	if err := runWithFakeBridge(t, f, cmd, "bob"); err != nil {
		t.Fatal(err)
	}
	if !f.seen("DELETE /api/v1/users/bob") {
		t.Error("delete with --confirm must reach the Bridge")
	}

	// Self-delete is refused before any delete request.
	f2 := newFakeBridge(t, "bob")
	cmd = newUsersDeleteCmd()
	if err := cmd.Flags().Set("confirm", "true"); err != nil {
		t.Fatal(err)
	}
	if err := runWithFakeBridge(t, f2, cmd, "bob"); err == nil {
		t.Fatal("self-delete must fail")
	}
	if f2.seen("DELETE /api/v1/users/bob") {
		t.Error("self-delete must not reach the Bridge")
	}
}

func TestUsersSetAdminArgValidation(t *testing.T) {
	f := newFakeBridge(t, "admin-a")
	cmd := newUsersSetAdminCmd()
	if err := runWithFakeBridge(t, f, cmd, "bob", "maybe"); err == nil {
		t.Fatal("set-admin with a non-boolean must fail")
	}
	if f.seen("/admin") {
		t.Error("no request may be made for a bad boolean")
	}
}

func TestUsersList(t *testing.T) {
	f := newFakeBridge(t, "admin-a")
	cmd := newUsersListCmd()
	if err := runWithFakeBridge(t, f, cmd); err != nil {
		t.Fatal(err)
	}
	if !f.seen("GET /api/v1/users") {
		t.Error("list must call GET /api/v1/users")
	}
}

func TestWriteSecretRefusesExistingFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secret")
	if err := writeSecret(path, "first"); err != nil {
		t.Fatal(err)
	}
	// The 0600 mode only applies at creation, so an existing file is
	// refused instead of silently reused.
	if err := writeSecret(path, "second"); err == nil {
		t.Error("writing to an existing secret file must fail")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(data)) != "first" {
		t.Errorf("existing file must be untouched, got %q", string(data))
	}
}

func TestUsersCreateFailsBeforeRequestOnBadSecretDestination(t *testing.T) {
	f := newFakeBridge(t, "admin-a")

	// A path that cannot be opened (missing directory).
	cmd := newUsersCreateCmd()
	if err := cmd.Flags().Set("password-out", filepath.Join(t.TempDir(), "no-such-dir", "pw")); err != nil {
		t.Fatal(err)
	}
	if err := runWithFakeBridge(t, f, cmd, "bob"); err == nil {
		t.Fatal("create with a bad --password-out path must fail")
	}
	if f.seen("POST /api/v1/users") {
		t.Error("the user must not be created when the destination cannot be opened")
	}

	// An existing file: the 0600 would not apply, so it is refused too.
	existing := filepath.Join(t.TempDir(), "pw")
	if err := os.WriteFile(existing, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd = newUsersCreateCmd()
	if err := cmd.Flags().Set("password-out", existing); err != nil {
		t.Fatal(err)
	}
	if err := runWithFakeBridge(t, f, cmd, "bob"); err == nil {
		t.Fatal("create onto an existing --password-out file must fail")
	}
	if f.seen("POST /api/v1/users") {
		t.Error("the user must not be created when the destination file already exists")
	}
}

func TestUsersResetPasswordFailsBeforeRequestOnBadDestination(t *testing.T) {
	f := newFakeBridge(t, "admin-a")
	cmd := newUsersResetPasswordCmd()
	if err := cmd.Flags().Set("password-out", filepath.Join(t.TempDir(), "no-such-dir", "pw")); err != nil {
		t.Fatal(err)
	}
	if err := runWithFakeBridge(t, f, cmd, "bob"); err == nil {
		t.Fatal("reset-password with a bad --password-out path must fail")
	}
	if f.seen("/password") {
		t.Error("the password must not be reset when the destination cannot be opened")
	}
}

func TestUsersDeleteRefusesWhenOverviewUnsupported(t *testing.T) {
	f := newFakeBridge(t, "admin-a")
	f.overviewUnsupported = true
	cmd := newUsersDeleteCmd()
	if err := cmd.Flags().Set("confirm", "true"); err != nil {
		t.Fatal(err)
	}
	err := runWithFakeBridge(t, f, cmd, "bob")
	if err == nil {
		t.Fatal("delete must fail when the bridge cannot report the overview")
	}
	if !strings.Contains(err.Error(), "refusing to delete") {
		t.Errorf("error must say the delete is refused, got %q", err.Error())
	}
	if f.seen("DELETE /api/v1/users/bob") {
		t.Error("a 501 overview must stop the delete")
	}
}

func TestPrintOverviewSeparatesPersonalAndSharedSchedules(t *testing.T) {
	enabled := true
	o := &userOwnedOverview{
		Username: "bob",
		Schedules: []struct {
			ID           string `json:"id"`
			Name         string `json:"name"`
			Cron         string `json:"cron"`
			Team         string `json:"team"`
			TeamID       string `json:"team_id"`
			TeamPersonal bool   `json:"team_personal"`
			Enabled      *bool  `json:"enabled"`
		}{
			{Name: "personal-cron", Team: "bob's workspace", TeamID: "11111111-1111-1111-1111-111111111111", TeamPersonal: true, Enabled: &enabled},
			{Name: "shared-cron", Team: "team-one", TeamID: "22222222-2222-2222-2222-222222222222", Enabled: &enabled},
		},
	}
	var buf strings.Builder
	printOverview(&buf, o)
	out := buf.String()
	if !strings.Contains(out, "schedules of their personal team (deleted with the user): 1") {
		t.Errorf("personal schedule count missing:\n%s", out)
	}
	if !strings.Contains(out, "schedules of shared teams (kept; only the membership goes): 1") {
		t.Errorf("shared schedule count missing:\n%s", out)
	}
}

func TestPrintOverviewTokenLastUsed(t *testing.T) {
	used := "2026-12-20T13:14:15Z"
	o := &userOwnedOverview{
		Username: "bob",
		Tokens: []struct {
			ID             string  `json:"id"`
			Name           string  `json:"name"`
			CreatedAt      string  `json:"created_at"`
			LastAccessedAt *string `json:"last_accessed_at"`
		}{
			{ID: "tok-1", Name: "used-token", CreatedAt: "2026-01-01T00:00:00Z", LastAccessedAt: &used},
			{ID: "tok-2", Name: "fresh-token", CreatedAt: "2026-01-03T00:00:00Z"},
		},
	}
	var buf strings.Builder
	printOverview(&buf, o)
	out := buf.String()
	if want := "used-token (tok-1, created 2026-01-01T00:00:00Z, last used " + used + ")"; !strings.Contains(out, want) {
		t.Errorf("used token line missing, want %q:\n%s", want, out)
	}
	if want := "fresh-token (tok-2, created 2026-01-03T00:00:00Z, never used)"; !strings.Contains(out, want) {
		t.Errorf("never-used token line missing, want %q:\n%s", want, out)
	}
}

func TestUsersInspectJSONIncludesTokenLastAccessed(t *testing.T) {
	f := newFakeBridge(t, "admin-a")

	// JSON output goes to stdout; capture it so the fields can be asserted.
	old := os.Stdout
	r, wpipe, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = wpipe
	err = func() error {
		defer func() { os.Stdout = old }()
		cmd := newUsersInspectCmd()
		err := runWithFakeBridge(t, f, cmd, "bob")
		wpipe.Close()
		return err
	}()
	if err != nil {
		t.Fatal(err)
	}
	var captured strings.Builder
	if _, err := io.Copy(&captured, r); err != nil {
		t.Fatal(err)
	}

	var overview userOwnedOverview
	if err := json.Unmarshal([]byte(captured.String()), &overview); err != nil {
		t.Fatalf("decoding JSON output: %v\n%s", err, captured.String())
	}
	if len(overview.Tokens) != 2 {
		t.Fatalf("want 2 tokens, got %d:\n%s", len(overview.Tokens), captured.String())
	}
	used := overview.Tokens[0]
	if used.LastAccessedAt == nil || *used.LastAccessedAt != "2026-12-20T13:14:15Z" {
		t.Errorf("used token must carry its last_accessed_at, got %+v", used.LastAccessedAt)
	}
	if overview.Tokens[1].LastAccessedAt != nil {
		t.Errorf("never-used token must have null last_accessed_at, got %q", *overview.Tokens[1].LastAccessedAt)
	}
}

func TestUsersDeleteWithoutConfirmShowsTokenLastUsed(t *testing.T) {
	f := newFakeBridge(t, "admin-a")

	// The overview (with the token last-used lines) goes to stderr.
	old := os.Stderr
	r, wpipe, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = wpipe
	err = func() error {
		defer func() { os.Stderr = old }()
		cmd := newUsersDeleteCmd()
		err := runWithFakeBridge(t, f, cmd, "bob")
		wpipe.Close()
		return err
	}()
	if err != nil {
		t.Fatal(err)
	}
	var captured strings.Builder
	if _, err := io.Copy(&captured, r); err != nil {
		t.Fatal(err)
	}

	out := captured.String()
	if !strings.Contains(out, "last used 2026-12-20T13:14:15Z") {
		t.Errorf("delete without --confirm must show the used token's last-used date:\n%s", out)
	}
	if !strings.Contains(out, "never used") {
		t.Errorf("delete without --confirm must show the never-used token:\n%s", out)
	}
	if f.seen("DELETE /api/v1/users/bob") {
		t.Error("delete without --confirm must not reach the Bridge")
	}
}
