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

package bridge

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/alcove-ai/alcove/internal/auth"
)

// UserOverviewStore answers "what does this user own" for the admin user
// overview endpoint. It implements auth.UserOverviewStore against PostgreSQL.
type UserOverviewStore struct {
	db *pgxpool.Pool
}

// NewUserOverviewStore creates a UserOverviewStore with the given pool.
func NewUserOverviewStore(db *pgxpool.Pool) *UserOverviewStore {
	return &UserOverviewStore{db: db}
}

// UserOwned returns the sessions the user submitted, the schedules of their
// teams, their personal API tokens, and their team memberships. Schedules
// belong to teams, so every team's schedules are listed, not only personal
// ones: deleting the user removes them from those teams, and the caller
// should see what hangs on the membership first.
func (s *UserOverviewStore) UserOwned(ctx context.Context, username string) (*auth.UserOwnedOverview, error) {
	overview := &auth.UserOwnedOverview{Username: username}

	// Team memberships.
	rows, err := s.db.Query(ctx, `
		SELECT t.id, t.name, t.is_personal
		FROM teams t
		JOIN team_members tm ON t.id = tm.team_id
		WHERE tm.username = $1
		ORDER BY t.is_personal DESC, t.name ASC
	`, username)
	if err != nil {
		return nil, fmt.Errorf("querying teams for %s: %w", username, err)
	}
	defer rows.Close()
	for rows.Next() {
		var t auth.OwnedTeam
		if err := rows.Scan(&t.ID, &t.Name, &t.IsPersonal); err != nil {
			return nil, fmt.Errorf("scanning team: %w", err)
		}
		overview.Teams = append(overview.Teams, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating teams: %w", err)
	}

	// Sessions submitted by the user.
	rows, err = s.db.Query(ctx, `
		SELECT id, COALESCE(team_id::text, ''), started_at, finished_at, exit_code, COALESCE(outcome, '')
		FROM sessions
		WHERE submitter = $1
		ORDER BY started_at DESC
		LIMIT 100
	`, username)
	if err != nil {
		return nil, fmt.Errorf("querying sessions for %s: %w", username, err)
	}
	defer rows.Close()
	for rows.Next() {
		var sess auth.OwnedSession
		if err := rows.Scan(&sess.ID, &sess.TeamID, &sess.StartedAt, &sess.FinishedAt, &sess.ExitCode, &sess.Outcome); err != nil {
			return nil, fmt.Errorf("scanning session: %w", err)
		}
		overview.Sessions = append(overview.Sessions, sess)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating sessions: %w", err)
	}

	// Schedules of the user's teams. The personal team's schedules are
	// marked: they go away with the user, while shared teams' schedules
	// stay with those teams.
	rows, err = s.db.Query(ctx, `
		SELECT s.id, s.name, s.cron, s.team_id, t.name, t.is_personal, s.enabled
		FROM schedules s
		JOIN team_members tm ON s.team_id = tm.team_id
		JOIN teams t ON t.id = s.team_id
		WHERE tm.username = $1
		ORDER BY t.is_personal DESC, t.name ASC, s.name ASC
	`, username)
	if err != nil {
		return nil, fmt.Errorf("querying schedules for %s: %w", username, err)
	}
	defer rows.Close()
	for rows.Next() {
		var sched auth.OwnedSchedule
		if err := rows.Scan(&sched.ID, &sched.Name, &sched.Cron, &sched.TeamID, &sched.Team, &sched.TeamPersonal, &sched.Enabled); err != nil {
			return nil, fmt.Errorf("scanning schedule: %w", err)
		}
		overview.Schedules = append(overview.Schedules, sched)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating schedules: %w", err)
	}

	// Personal API tokens.
	rows, err = s.db.Query(ctx, `
		SELECT id, username, name, created_at, last_accessed_at
		FROM personal_api_tokens
		WHERE username = $1
		ORDER BY created_at DESC
	`, username)
	if err != nil {
		return nil, fmt.Errorf("querying tokens for %s: %w", username, err)
	}
	defer rows.Close()
	for rows.Next() {
		var tok auth.PersonalAPIToken
		if err := rows.Scan(&tok.ID, &tok.Username, &tok.Name, &tok.CreatedAt, &tok.LastAccessedAt); err != nil {
			return nil, fmt.Errorf("scanning token: %w", err)
		}
		overview.Tokens = append(overview.Tokens, tok)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating tokens: %w", err)
	}

	return overview, nil
}
