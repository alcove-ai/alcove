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
	"log"

	"github.com/alcove-ai/alcove/internal/auth"
)

// applyAdminReset ensures an admin user exists with the password given through
// ADMIN_RESET_PASSWORD. It is used when switching from rh-identity to the
// postgres backend on a database that already has SSO-provisioned users (who
// have no passwords), so the install gets a password login right away.
//
// The reset is idempotent: when the stored password already matches, nothing
// is written, so the secret stays the single place the password is changed
// (change it in the secret, the next rollout applies it) and restarts do not
// churn the admin user's tokens, teams, or updated_at.
func applyAdminReset(ctx context.Context, store *auth.PgStore, users []auth.UserInfo, resetPw string) {
	adminExists := false
	for _, u := range users {
		if u.Username == "admin" {
			adminExists = true
			break
		}
	}

	if adminExists {
		if match, err := store.VerifyUserPassword(ctx, "admin", resetPw); err == nil && match {
			log.Printf("admin password already matches (ADMIN_RESET_PASSWORD), skipping reset")
			return
		}
		if err := store.ChangePassword(ctx, "admin", resetPw); err != nil {
			log.Fatalf("resetting admin password: %v", err)
		}
		if err := store.SetAdmin(ctx, "admin", true); err != nil {
			log.Fatalf("restoring admin flag: %v", err)
		}
		log.Printf("admin user reset with provided password (ADMIN_RESET_PASSWORD)")
		return
	}

	if err := store.CreateUser(ctx, "admin", resetPw, true); err != nil {
		log.Fatalf("resetting admin password: %v", err)
	}
	log.Printf("admin user reset with provided password (ADMIN_RESET_PASSWORD)")
}
