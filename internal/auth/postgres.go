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
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"
)

const (
	pgSessionExpiry   = 8 * time.Hour
	pgMaxFailed       = 5
	pgFailedWindow    = 15 * time.Minute
	pgLockoutDuration = 30 * time.Minute
)

// PgStore implements Authenticator and UserManager backed by PostgreSQL.
// Rate limiting is kept in-memory for simplicity; sessions and users are
// persisted in the database.
type PgStore struct {
	db       *pgxpool.Pool
	mu       sync.RWMutex
	failures map[string]*failureRecord // rate limiting stays in-memory
}

// NewPgStore creates a new PostgreSQL-backed auth store. It starts a background
// goroutine that cleans up expired sessions every hour.
func NewPgStore(db *pgxpool.Pool) *PgStore {
	s := &PgStore{
		db:       db,
		failures: make(map[string]*failureRecord),
	}

	// Background cleanup of expired sessions.
	go func() {
		ticker := time.NewTicker(1 * time.Hour)
		defer ticker.Stop()
		for range ticker.C {
			s.db.Exec(context.Background(),
				"DELETE FROM auth_sessions WHERE expires_at < NOW()")
		}
	}()

	return s
}

// ValidateCredentials checks username/password with rate limiting without
// creating a session. Returns the username on success.
func (s *PgStore) ValidateCredentials(username, password string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Check lockout.
	if rec, ok := s.failures[username]; ok && rec.LockedAt != nil {
		if time.Since(*rec.LockedAt) < pgLockoutDuration {
			return "", fmt.Errorf("account locked, try again later")
		}
		// Lockout expired — reset.
		delete(s.failures, username)
	}

	// Look up the user.
	var hash string
	err := s.db.QueryRow(context.Background(),
		"SELECT password FROM auth_users WHERE username = $1", username).Scan(&hash)
	if err != nil || !VerifyPassword(hash, password) {
		// Account password didn't match — try personal API tokens
		if validatedUser, tokenErr := s.validateAPIToken(context.Background(), username, password); tokenErr == nil {
			// Clear failures on API token success.
			delete(s.failures, username)
			return validatedUser, nil
		}

		s.pgRecordFailure(username)
		return "", fmt.Errorf("invalid credentials")
	}

	// Clear failures on success.
	delete(s.failures, username)

	return username, nil
}

// Authenticate checks username/password with rate limiting and returns a
// session token on success. The token is persisted in PostgreSQL.
func (s *PgStore) Authenticate(username, password string) (string, error) {
	// Validate credentials first
	validatedUser, err := s.ValidateCredentials(username, password)
	if err != nil {
		return "", err
	}

	// Generate session token.
	token, err := generateToken()
	if err != nil {
		return "", fmt.Errorf("generating token: %w", err)
	}

	// Persist session.
	expiresAt := time.Now().Add(pgSessionExpiry)
	_, err = s.db.Exec(context.Background(),
		"INSERT INTO auth_sessions (token, username, expires_at, created_at) VALUES ($1, $2, $3, $4)",
		token, validatedUser, expiresAt, time.Now())
	if err != nil {
		return "", fmt.Errorf("creating session: %w", err)
	}

	return token, nil
}

// ValidateToken checks if a token is valid and returns the associated username.
func (s *PgStore) ValidateToken(token string) (string, bool) {
	var username string
	var expiresAt time.Time
	err := s.db.QueryRow(context.Background(),
		"SELECT username, expires_at FROM auth_sessions WHERE token = $1", token).Scan(&username, &expiresAt)
	if err != nil {
		return "", false
	}

	if time.Now().After(expiresAt) {
		// Clean up the expired token.
		s.db.Exec(context.Background(),
			"DELETE FROM auth_sessions WHERE token = $1", token)
		return "", false
	}

	return username, true
}

// InvalidateToken removes a session token.
func (s *PgStore) InvalidateToken(token string) {
	s.db.Exec(context.Background(),
		"DELETE FROM auth_sessions WHERE token = $1", token)
}

// pgRecordFailure tracks a failed login attempt for rate limiting.
// Must be called with s.mu held.
func (s *PgStore) pgRecordFailure(username string) {
	rec, ok := s.failures[username]
	if !ok {
		rec = &failureRecord{}
		s.failures[username] = rec
	}

	now := time.Now()
	cutoff := now.Add(-pgFailedWindow)

	// Prune old attempts.
	valid := rec.Attempts[:0]
	for _, t := range rec.Attempts {
		if t.After(cutoff) {
			valid = append(valid, t)
		}
	}
	valid = append(valid, now)
	rec.Attempts = valid

	if len(rec.Attempts) >= pgMaxFailed {
		rec.LockedAt = &now
	}
}

// --- UserManager methods ---

// CreateUser creates a new user with the given username and password.
// Also creates a personal team for the user.
func (s *PgStore) CreateUser(ctx context.Context, username, password string, isAdmin bool) error {
	hash, err := HashPassword(password)
	if err != nil {
		return fmt.Errorf("hashing password: %w", err)
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	_, err = tx.Exec(ctx,
		"INSERT INTO auth_users (username, password, is_admin, created_at, updated_at) VALUES ($1, $2, $3, NOW(), NOW())",
		username, hash, isAdmin)
	if err != nil {
		return fmt.Errorf("creating user: %w", err)
	}

	// Create personal team.
	teamID := uuid.New().String()
	teamName := username + "'s workspace"
	_, err = tx.Exec(ctx,
		"INSERT INTO teams (id, name, is_personal, created_at) VALUES ($1, $2, true, NOW())",
		teamID, teamName)
	if err != nil {
		return fmt.Errorf("creating personal team: %w", err)
	}
	_, err = tx.Exec(ctx,
		"INSERT INTO team_members (team_id, username) VALUES ($1, $2)",
		teamID, username)
	if err != nil {
		return fmt.Errorf("adding user to personal team: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("committing transaction: %w", err)
	}
	return nil
}

// ErrRunningRun is returned by DeleteUser when the user's personal team
// still has a running session or workflow run; the run is named in the
// error text.
var ErrRunningRun = errors.New("a run is still in progress")

// DeleteUser removes a user by username, together with everything that would
// otherwise be left dangling: all team memberships and the personal team with
// its schedules, credentials, agents, workflows, security profiles, and team
// tools. Sessions and workflow runs the user submitted are history and stay
// (detached from the deleted personal team); personal API tokens cascade.
// All of it happens in one transaction: either the user is fully gone or not
// at all.
//
// Deleting is refused while the personal team has a running session or
// workflow run: a run in flight must not lose its team mid-flight.
func (s *PgStore) DeleteUser(ctx context.Context, username string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	// The personal team must be found before the memberships go: it is
	// identified by the membership row.
	var personalTeamID string
	err = tx.QueryRow(ctx, `
		SELECT t.id
		FROM teams t
		JOIN team_members tm ON tm.team_id = t.id
		WHERE tm.username = $1 AND t.is_personal
		LIMIT 1`, username).Scan(&personalTeamID)
	hasPersonalTeam := true
	if errors.Is(err, pgx.ErrNoRows) {
		hasPersonalTeam = false
	} else if err != nil {
		return fmt.Errorf("finding personal team: %w", err)
	}

	if hasPersonalTeam {
		// Refuse while a run of the personal team is still going, and
		// name it so the admin knows what to wait for or stop.
		var runningID string
		err := tx.QueryRow(ctx, `
			SELECT id FROM sessions
			WHERE team_id = $1 AND outcome = 'running'
			LIMIT 1`, personalTeamID).Scan(&runningID)
		if err == nil {
			return fmt.Errorf("%w: session %s is still running; wait for it to finish or stop it before deleting %s", ErrRunningRun, runningID, username)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("checking running sessions: %w", err)
		}
		err = tx.QueryRow(ctx, `
			SELECT id FROM workflow_runs
			WHERE team_id = $1 AND status = 'running'
			LIMIT 1`, personalTeamID).Scan(&runningID)
		if err == nil {
			return fmt.Errorf("%w: workflow run %s is still running; wait for it to finish or stop it before deleting %s", ErrRunningRun, runningID, username)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("checking running workflow runs: %w", err)
		}
	}

	// Remove the memberships (shared teams keep their other members).
	if _, err := tx.Exec(ctx,
		"DELETE FROM team_members WHERE username = $1", username); err != nil {
		return fmt.Errorf("removing team memberships: %w", err)
	}

	if hasPersonalTeam {
		teamID := personalTeamID
		// Everything owned by the personal team goes with it. The resource
		// tables have plain foreign keys to teams, so each is deleted
		// explicitly; team_members, team_settings, and catalog toggles
		// cascade; sessions and workflow_runs detach (ON DELETE SET NULL).
		for _, table := range []string{
			"schedules",
			"provider_credentials",
			"security_profiles",
			"agent_definitions",
			"workflows",
			"mcp_tools",
		} {
			if _, err := tx.Exec(ctx,
				"DELETE FROM "+table+" WHERE team_id = $1", teamID); err != nil {
				return fmt.Errorf("removing %s of the personal team: %w", table, err)
			}
		}
		if _, err := tx.Exec(ctx,
			"DELETE FROM teams WHERE id = $1", teamID); err != nil {
			return fmt.Errorf("deleting personal team: %w", err)
		}
	}

	tag, err := tx.Exec(ctx,
		"DELETE FROM auth_users WHERE username = $1", username)
	if err != nil {
		return fmt.Errorf("deleting user: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("user not found: %s", username)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("committing transaction: %w", err)
	}
	return nil
}

// ListUsers returns all users ordered by creation time.
func (s *PgStore) ListUsers(ctx context.Context) ([]UserInfo, error) {
	rows, err := s.db.Query(ctx, `
		SELECT
			u.username,
			u.created_at,
			u.is_admin,
			COALESCE(s.session_count, 0) as session_count,
			u.password IS NOT NULL AS has_password
		FROM auth_users u
		LEFT JOIN (
			SELECT submitter, COUNT(*) as session_count
			FROM sessions
			GROUP BY submitter
		) s ON u.username = s.submitter
		ORDER BY u.created_at`)
	if err != nil {
		return nil, fmt.Errorf("listing users: %w", err)
	}
	defer rows.Close()

	users := []UserInfo{} // empty slice, not nil
	for rows.Next() {
		var u UserInfo
		if err := rows.Scan(&u.Username, &u.CreatedAt, &u.IsAdmin, &u.SessionCount, &u.HasPassword); err != nil {
			return nil, fmt.Errorf("scanning user: %w", err)
		}
		users = append(users, u)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating users: %w", err)
	}
	return users, nil
}

// ChangePassword updates a user's password.
func (s *PgStore) ChangePassword(ctx context.Context, username, newPassword string) error {
	hash, err := HashPassword(newPassword)
	if err != nil {
		return fmt.Errorf("hashing password: %w", err)
	}

	tag, err := s.db.Exec(ctx,
		"UPDATE auth_users SET password = $1, updated_at = NOW() WHERE username = $2",
		hash, username)
	if err != nil {
		return fmt.Errorf("changing password: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("user not found: %s", username)
	}
	return nil
}

// SetAdmin updates the admin flag for a user.
func (s *PgStore) SetAdmin(ctx context.Context, username string, isAdmin bool) error {
	tag, err := s.db.Exec(ctx,
		"UPDATE auth_users SET is_admin = $1, updated_at = NOW() WHERE username = $2",
		isAdmin, username)
	if err != nil {
		return fmt.Errorf("setting admin flag: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("user not found: %s", username)
	}
	return nil
}

// UserExists reports whether a user account with the given username exists.
func (s *PgStore) UserExists(ctx context.Context, username string) (bool, error) {
	var one int
	err := s.db.QueryRow(ctx,
		"SELECT 1 FROM auth_users WHERE username = $1", username).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("checking user exists: %w", err)
	}
	return true, nil
}

// IsAdmin returns whether the given user has admin privileges.
func (s *PgStore) IsAdmin(ctx context.Context, username string) (bool, error) {
	var isAdmin bool
	err := s.db.QueryRow(ctx,
		"SELECT is_admin FROM auth_users WHERE username = $1", username).Scan(&isAdmin)
	if err != nil {
		return false, fmt.Errorf("checking admin status: %w", err)
	}
	return isAdmin, nil
}

// VerifyUserPassword checks if the given password matches the stored hash for the user.
func (s *PgStore) VerifyUserPassword(ctx context.Context, username, password string) (bool, error) {
	var hash string
	err := s.db.QueryRow(ctx, "SELECT password FROM auth_users WHERE username = $1", username).Scan(&hash)
	if err != nil {
		return false, fmt.Errorf("user not found: %w", err)
	}
	return VerifyPassword(hash, password), nil
}

// DefaultAdminPassword is the password a freshly created admin account gets.
const DefaultAdminPassword = "admin"

// CheckPasswordStartupGuard verifies the postgres backend can serve password
// login without locking everybody out. It applies only when the database
// already has single sign-on accounts (provisioned by the rh-identity or
// openshift-oauth backends): fresh installs, which start with the default
// admin account, are untouched.
//
// It refuses when no admin has a password, or when any admin still has the
// default password. Callers treat a refusal as a startup failure; deployments
// roll with one replica, so the previous pod keeps serving.
func (s *PgStore) CheckPasswordStartupGuard(ctx context.Context) error {
	var ssoCount int
	err := s.db.QueryRow(ctx,
		`SELECT COUNT(*) FROM auth_users WHERE auth_source IN ('rh-identity', 'openshift-oauth')`,
	).Scan(&ssoCount)
	if err != nil {
		return fmt.Errorf("counting single sign-on users: %w", err)
	}
	if ssoCount == 0 {
		return nil
	}

	rows, err := s.db.Query(ctx,
		`SELECT username, COALESCE(password, '') FROM auth_users WHERE is_admin`)
	if err != nil {
		return fmt.Errorf("listing admins: %w", err)
	}
	defer rows.Close()

	adminWithPassword := false
	var defaultAdmins []string
	for rows.Next() {
		var username, hash string
		if err := rows.Scan(&username, &hash); err != nil {
			return fmt.Errorf("scanning admin: %w", err)
		}
		if hash == "" {
			continue
		}
		if VerifyPassword(hash, DefaultAdminPassword) {
			defaultAdmins = append(defaultAdmins, username)
			continue
		}
		adminWithPassword = true
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating admins: %w", err)
	}

	if len(defaultAdmins) > 0 {
		return fmt.Errorf("admin %s still has the default password; change it before switching the install to password login (sign in with single sign-on and set a password from the Users page)", strings.Join(defaultAdmins, ", "))
	}
	if !adminWithPassword {
		return fmt.Errorf("no admin has a password; set one before switching the install to password login (sign in with single sign-on and set a password from the Users page)")
	}
	return nil
}

// SeedUsers inserts users from a config map (username -> hash) without
// overwriting existing entries. This is idempotent — YAML users seed on first
// run but never overwrite API-changed passwords.
func (s *PgStore) SeedUsers(ctx context.Context, users map[string]string) error {
	for username, hash := range users {
		_, err := s.db.Exec(ctx,
			"INSERT INTO auth_users (username, password, created_at, updated_at) VALUES ($1, $2, NOW(), NOW()) ON CONFLICT (username) DO NOTHING",
			username, hash)
		if err != nil {
			return fmt.Errorf("seeding user %s: %w", username, err)
		}
	}
	return nil
}

// PersonalAPIToken represents a user's personal API token
type PersonalAPIToken struct {
	ID             string     `json:"id"`
	Username       string     `json:"username"`
	Name           string     `json:"name"`
	CreatedAt      time.Time  `json:"created_at"`
	LastAccessedAt *time.Time `json:"last_accessed_at"`
}

// CreatePersonalAPITokenResponse includes the raw token (shown only once)
type CreatePersonalAPITokenResponse struct {
	PersonalAPIToken
	Token string `json:"token"`
}

// generateAPIToken creates a new API token with the "apat_" prefix
func generateAPIToken() (string, error) {
	b := make([]byte, 20) // 40 hex chars
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "apat_" + hex.EncodeToString(b), nil
}

// CreatePersonalAPIToken creates a new personal API token for the user
func (s *PgStore) CreatePersonalAPIToken(ctx context.Context, username, name string) (*CreatePersonalAPITokenResponse, error) {
	// Generate token and ID
	token, err := generateAPIToken()
	if err != nil {
		return nil, fmt.Errorf("generating API token: %w", err)
	}

	tokenID := uuid.New().String()

	// Hash the token using bcrypt
	tokenHash, err := bcrypt.GenerateFromPassword([]byte(token), bcrypt.DefaultCost)
	if err != nil {
		return nil, fmt.Errorf("hashing token: %w", err)
	}

	// Insert into database
	var createdAt time.Time
	err = s.db.QueryRow(ctx,
		"INSERT INTO personal_api_tokens (id, username, name, token_hash, created_at) VALUES ($1, $2, $3, $4, NOW()) RETURNING created_at",
		tokenID, username, name, string(tokenHash)).Scan(&createdAt)
	if err != nil {
		return nil, fmt.Errorf("creating API token: %w", err)
	}

	return &CreatePersonalAPITokenResponse{
		PersonalAPIToken: PersonalAPIToken{
			ID:        tokenID,
			Username:  username,
			Name:      name,
			CreatedAt: createdAt,
		},
		Token: token,
	}, nil
}

// ListPersonalAPITokens returns all personal API tokens for a user
func (s *PgStore) ListPersonalAPITokens(ctx context.Context, username string) ([]PersonalAPIToken, error) {
	rows, err := s.db.Query(ctx,
		"SELECT id, username, name, created_at, last_accessed_at FROM personal_api_tokens WHERE username = $1 ORDER BY created_at DESC",
		username)
	if err != nil {
		return nil, fmt.Errorf("listing API tokens: %w", err)
	}
	defer rows.Close()

	var tokens []PersonalAPIToken
	for rows.Next() {
		var token PersonalAPIToken
		if err := rows.Scan(&token.ID, &token.Username, &token.Name, &token.CreatedAt, &token.LastAccessedAt); err != nil {
			return nil, fmt.Errorf("scanning API token: %w", err)
		}
		tokens = append(tokens, token)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating API tokens: %w", err)
	}

	return tokens, nil
}

// DeletePersonalAPIToken removes a personal API token
func (s *PgStore) DeletePersonalAPIToken(ctx context.Context, username, tokenID string) error {
	tag, err := s.db.Exec(ctx,
		"DELETE FROM personal_api_tokens WHERE id = $1 AND username = $2",
		tokenID, username)
	if err != nil {
		return fmt.Errorf("deleting API token: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("API token not found or not owned by user")
	}
	return nil
}

// validateAPIToken checks if a token is valid for the given username and updates last_accessed_at
func (s *PgStore) validateAPIToken(ctx context.Context, username, token string) (string, error) {
	// Get all tokens for the user
	rows, err := s.db.Query(ctx,
		"SELECT id, token_hash FROM personal_api_tokens WHERE username = $1",
		username)
	if err != nil {
		return "", fmt.Errorf("querying API tokens: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var tokenID, tokenHash string
		if err := rows.Scan(&tokenID, &tokenHash); err != nil {
			continue
		}

		// Check if this token matches
		if err := bcrypt.CompareHashAndPassword([]byte(tokenHash), []byte(token)); err == nil {
			// Token matches - update last accessed time asynchronously
			go func(id string) {
				ctx := context.Background()
				_, err := s.db.Exec(ctx,
					"UPDATE personal_api_tokens SET last_accessed_at = NOW() WHERE id = $1",
					id)
				if err != nil {
					// Log but don't fail the authentication
					log.Printf("warning: failed to update token last_accessed_at: %v", err)
				}
			}(tokenID)

			return username, nil
		}
	}

	return "", fmt.Errorf("invalid token")
}
