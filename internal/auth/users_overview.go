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
	"time"
)

// OwnedSession is a session submitted by a user, as shown in a user overview.
type OwnedSession struct {
	ID         string     `json:"id"`
	TeamID     string     `json:"team_id"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	ExitCode   *int       `json:"exit_code,omitempty"`
	Outcome    string     `json:"outcome,omitempty"`
}

// OwnedSchedule is a schedule of a team the user belongs to, as shown in a
// user overview. Schedules belong to teams, not users, so this lists the
// schedules of every team the user is a member of.
type OwnedSchedule struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Cron   string `json:"cron"`
	TeamID string `json:"team_id"`
	Team   string `json:"team"`
	// TeamPersonal says the schedule hangs on the user's personal team, so
	// deleting the user deletes it. Schedules of shared teams stay.
	TeamPersonal bool `json:"team_personal"`
	// Enabled is nil when unknown (the query cannot read the column).
	Enabled *bool `json:"enabled,omitempty"`
}

// OwnedTeam is a team the user is a member of.
type OwnedTeam struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	IsPersonal bool   `json:"is_personal"`
}

// UserOwnedOverview summarizes what a user owns or is tied to: sessions they
// submitted, schedules of their teams, their personal API tokens, and their
// team memberships. It backs the admin overview endpoint and the CLI delete
// guard, which shows it before deleting an account.
type UserOwnedOverview struct {
	Username  string             `json:"username"`
	Sessions  []OwnedSession     `json:"sessions"`
	Schedules []OwnedSchedule    `json:"schedules"`
	Tokens    []PersonalAPIToken `json:"tokens"`
	Teams     []OwnedTeam        `json:"teams"`
}

// UserOverviewStore lists what a user owns, straight from the database. The
// postgres-backed implementation lives in internal/bridge; backends without
// one leave the overview endpoint disabled.
type UserOverviewStore interface {
	UserOwned(ctx context.Context, username string) (*UserOwnedOverview, error)
}

// UserTokenStore mints and lists personal API tokens for an arbitrary user.
// The self-service endpoints only ever mint for the caller, so admin-created
// tokens for service accounts go through this interface.
type UserTokenStore interface {
	CreatePersonalAPIToken(ctx context.Context, username, name string) (*CreatePersonalAPITokenResponse, error)
	ListPersonalAPITokens(ctx context.Context, username string) ([]PersonalAPIToken, error)
}
