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
	"os"
	"testing"

	"github.com/alcove-ai/alcove/internal/auth"
	bridge "github.com/alcove-ai/alcove/internal/bridge"
	"github.com/jackc/pgx/v5/pgxpool"
)

// setupAdminResetDB returns a migrated test database with the admin user from
// any earlier run cleaned up, so tests start from a known state.
func setupAdminResetDB(t *testing.T) (*auth.PgStore, *pgxpool.Pool) {
	t.Helper()

	databaseURL := os.Getenv("ALCOVE_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("ALCOVE_TEST_DATABASE_URL is not set")
	}

	ctx := context.Background()
	db, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(db.Close)

	if err := bridge.Migrate(ctx, db); err != nil {
		t.Fatalf("migrate test database: %v", err)
	}

	// Remove the admin user and its personal team from earlier runs.
	if _, err := db.Exec(ctx, `DELETE FROM team_members WHERE team_id IN
		(SELECT id FROM teams WHERE name = 'admin''s workspace')`); err != nil {
		t.Fatalf("clean team members: %v", err)
	}
	if _, err := db.Exec(ctx, `DELETE FROM teams WHERE name = 'admin''s workspace'`); err != nil {
		t.Fatalf("clean teams: %v", err)
	}
	if _, err := db.Exec(ctx, `DELETE FROM auth_users WHERE username = 'admin'`); err != nil {
		t.Fatalf("clean admin user: %v", err)
	}

	return auth.NewPgStore(db), db
}

// seedSSOUser inserts an rh-identity-provisioned user: no password, only the
// trusted-header path ever authenticated them.
func seedSSOUser(t *testing.T, db *pgxpool.Pool, username string) {
	t.Helper()

	ctx := context.Background()
	if _, err := db.Exec(ctx,
		`INSERT INTO auth_users (username, password, is_admin, auth_source, created_at, updated_at)
		 VALUES ($1, NULL, false, 'rh-identity', NOW(), NOW())`, username); err != nil {
		t.Fatalf("seed SSO user: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(ctx, `DELETE FROM auth_users WHERE username = $1`, username)
	})
}

func adminUpdatedAt(t *testing.T, db *pgxpool.Pool) string {
	t.Helper()

	var updatedAt string
	err := db.QueryRow(context.Background(),
		`SELECT updated_at::text FROM auth_users WHERE username = 'admin'`).Scan(&updatedAt)
	if err != nil {
		t.Fatalf("read admin updated_at: %v", err)
	}
	return updatedAt
}

func adminPersonalTeamCount(t *testing.T, db *pgxpool.Pool) int {
	t.Helper()

	var count int
	err := db.QueryRow(context.Background(),
		`SELECT COUNT(*) FROM teams WHERE name = 'admin''s workspace'`).Scan(&count)
	if err != nil {
		t.Fatalf("count admin personal teams: %v", err)
	}
	return count
}

// TestApplyAdminReset covers the switch from rh-identity to the postgres
// backend on a database that already has SSO-provisioned users.
func TestApplyAdminReset(t *testing.T) {
	store, db := setupAdminResetDB(t)
	ctx := context.Background()

	seedSSOUser(t, db, "sso-user@example.com")

	users, err := store.ListUsers(ctx)
	if err != nil {
		t.Fatalf("list users: %v", err)
	}
	if len(users) == 0 {
		t.Fatal("expected seeded SSO users in list")
	}

	// The switch itself: no admin exists yet, the reset creates one with the
	// password from the secret.
	applyAdminReset(ctx, store, users, "vault-password-1")

	if _, err := store.Authenticate("admin", "vault-password-1"); err != nil {
		t.Errorf("admin cannot log in with the reset password: %v", err)
	}
	// The default password must not work after the switch.
	if _, err := store.Authenticate("admin", "admin"); err == nil {
		t.Error("admin logged in with the default password after the switch")
	}

	// Restart with the same password: the reset must be skipped, leaving the
	// user row untouched.
	users, err = store.ListUsers(ctx)
	if err != nil {
		t.Fatalf("list users: %v", err)
	}
	before := adminUpdatedAt(t, db)
	applyAdminReset(ctx, store, users, "vault-password-1")
	if got := adminUpdatedAt(t, db); got != before {
		t.Errorf("reset with matching password rewrote the user row: %s -> %s", before, got)
	}
	if got := adminPersonalTeamCount(t, db); got != 1 {
		t.Errorf("personal team count = %d, want 1", got)
	}

	// Password rotation through the secret: the mismatch updates the password
	// in place instead of recreating the user.
	applyAdminReset(ctx, store, users, "vault-password-2")
	if _, err := store.Authenticate("admin", "vault-password-1"); err == nil {
		t.Error("admin logged in with the old password after rotation")
	}
	if _, err := store.Authenticate("admin", "vault-password-2"); err != nil {
		t.Errorf("admin cannot log in with the rotated password: %v", err)
	}
	if got := adminPersonalTeamCount(t, db); got != 1 {
		t.Errorf("personal team count after rotation = %d, want 1", got)
	}
	isAdmin, err := store.IsAdmin(ctx, "admin")
	if err != nil || !isAdmin {
		t.Errorf("admin flag after rotation = %v, %v; want true, nil", isAdmin, err)
	}
}
