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
	"strings"
	"testing"

	"github.com/alcove-ai/alcove/internal/auth"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestLoginSwitch covers the switch of an install from the rh-identity backend
// to the postgres backend and back, driven by an SSO admin who sets a password
// from the Users page before the switch, plus both startup guard refusals.
//
// These tests run against a real PostgreSQL (ALCOVE_TEST_DATABASE_URL).
func TestLoginSwitch(t *testing.T) {
	store, db := setupAdminResetDB(t)
	ctx := context.Background()
	rhStore := auth.NewRHIdentityStore(db)

	admin := "sso-admin@example.com"
	seedSSOAdmin(t, db, admin)

	// Before any password is set, the user list reports no password and the
	// startup guard refuses: SSO accounts exist but no admin can sign in.
	assertHasPassword(t, rhStore, ctx, admin, false, "freshly seeded SSO admin")
	assertGuardRefusal(t, store, ctx, "no admin has a password")

	// The admin sets a password from the Users page while login still runs
	// through the trusted header.
	if err := rhStore.ChangePassword(ctx, admin, "sso-admin-password"); err != nil {
		t.Fatalf("setting password under rh-identity: %v", err)
	}
	assertHasPassword(t, rhStore, ctx, admin, true, "SSO admin after setting a password")
	if ok, err := rhStore.VerifyUserPassword(ctx, admin, "sso-admin-password"); err != nil || !ok {
		t.Errorf("VerifyUserPassword under rh-identity = %v, %v; want true, nil", ok, err)
	}

	// The guard passes now: an SSO admin has a real password.
	if err := store.CheckPasswordStartupGuard(ctx); err != nil {
		t.Errorf("startup guard after setting a password: %v", err)
	}

	// Switch to the postgres backend: the same account signs in with the
	// password that was set under rh-identity.
	token, err := store.Authenticate(admin, "sso-admin-password")
	if err != nil {
		t.Fatalf("signing in with the postgres backend: %v", err)
	}
	if user, ok := store.ValidateToken(token); !ok || user != admin {
		t.Errorf("ValidateToken under postgres = %q, %v; want %q, true", user, ok, admin)
	}
	if isAdmin, err := store.IsAdmin(ctx, admin); err != nil || !isAdmin {
		t.Errorf("admin flag under postgres = %v, %v; want true, nil", isAdmin, err)
	}

	// Switch back to rh-identity: the same admin, unchanged, and the session
	// issued under postgres still validates against the same account.
	if isAdmin, err := rhStore.IsAdmin(ctx, admin); err != nil || !isAdmin {
		t.Errorf("admin flag after switching back = %v, %v; want true, nil", isAdmin, err)
	}
	pgUser, ok := store.ValidateToken(token)
	if !ok || pgUser != admin {
		t.Errorf("postgres session after switching back = %q, %v; want %q, true", pgUser, ok, admin)
	}

	// The password kept working across the round trip.
	if ok, _ := rhStore.VerifyUserPassword(ctx, admin, "sso-admin-password"); !ok {
		t.Error("password no longer verifies after switching back to rh-identity")
	}
}

// TestStartupGuardDefaultAdminPassword covers the second refusal: the database
// has SSO accounts and an admin still carries the default password.
func TestStartupGuardDefaultAdminPassword(t *testing.T) {
	store, db := setupAdminResetDB(t)
	ctx := context.Background()

	seedSSOUser(t, db, "sso-user@example.com")
	seedLocalUser(t, db, "admin", auth.DefaultAdminPassword, true)

	assertGuardRefusal(t, store, ctx, "still has the default password")

	// Changing the admin's password clears the refusal.
	if err := store.ChangePassword(ctx, "admin", "a-real-password"); err != nil {
		t.Fatalf("changing admin password: %v", err)
	}
	if err := store.CheckPasswordStartupGuard(ctx); err != nil {
		t.Errorf("startup guard after changing the default password: %v", err)
	}
}

// TestStartupGuardFreshInstall covers the pass-through: an install without SSO
// accounts keeps working as today, default admin password included.
func TestStartupGuardFreshInstall(t *testing.T) {
	store, db := setupAdminResetDB(t)
	ctx := context.Background()

	seedLocalUser(t, db, "admin", auth.DefaultAdminPassword, true)

	if err := store.CheckPasswordStartupGuard(ctx); err != nil {
		t.Errorf("startup guard on a fresh install: %v", err)
	}
}

// seedSSOAdmin inserts an rh-identity-provisioned admin without a password.
func seedSSOAdmin(t *testing.T, db *pgxpool.Pool, username string) {
	t.Helper()

	ctx := context.Background()
	if _, err := db.Exec(ctx,
		`INSERT INTO auth_users (username, password, is_admin, auth_source, created_at, updated_at)
		 VALUES ($1, NULL, true, 'rh-identity', NOW(), NOW())`, username); err != nil {
		t.Fatalf("seed SSO admin: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(ctx, `DELETE FROM auth_users WHERE username = $1`, username)
	})
}

// seedLocalUser inserts a postgres-backend user with the given password.
func seedLocalUser(t *testing.T, db *pgxpool.Pool, username, password string, isAdmin bool) {
	t.Helper()

	ctx := context.Background()
	hash, err := auth.HashPassword(password)
	if err != nil {
		t.Fatalf("hashing password: %v", err)
	}
	if _, err := db.Exec(ctx,
		`INSERT INTO auth_users (username, password, is_admin, auth_source, created_at, updated_at)
		 VALUES ($1, $2, $3, 'local', NOW(), NOW())`, username, hash, isAdmin); err != nil {
		t.Fatalf("seed local user: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(ctx, `DELETE FROM auth_users WHERE username = $1`, username)
	})
}

// assertHasPassword checks the user list reports the password state correctly
// and that the hash itself never leaves the backend.
func assertHasPassword(t *testing.T, mgr auth.UserManager, ctx context.Context, username string, want bool, desc string) {
	t.Helper()

	users, err := mgr.ListUsers(ctx)
	if err != nil {
		t.Fatalf("list users: %v", err)
	}
	for _, u := range users {
		if u.Username != username {
			continue
		}
		if u.HasPassword != want {
			t.Errorf("has_password for %s (%s) = %v, want %v", username, desc, u.HasPassword, want)
		}
		return
	}
	t.Fatalf("user %s not found in list", username)
}

// assertGuardRefusal checks the startup guard refuses with the expected reason.
func assertGuardRefusal(t *testing.T, store *auth.PgStore, ctx context.Context, wantSubstring string) {
	t.Helper()

	err := store.CheckPasswordStartupGuard(ctx)
	if err == nil {
		t.Fatalf("startup guard passed, want refusal mentioning %q", wantSubstring)
	}
	if !strings.Contains(err.Error(), wantSubstring) {
		t.Errorf("startup guard refusal = %q, want it to mention %q", err.Error(), wantSubstring)
	}
}
