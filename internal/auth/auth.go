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

// Package auth provides authentication and session management for Bridge.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/argon2"
)

const (
	// Argon2id parameters per architecture-decisions.md.
	argonMemory      = 64 * 1024 // 64 MB
	argonIterations  = 3
	argonParallelism = 4
	argonKeyLength   = 32
	argonSaltLength  = 16

	// Session and rate-limiting constants.
	tokenBytes        = 32
	sessionExpiry     = 8 * time.Hour
	maxFailedAttempts = 5
	failedWindow      = 15 * time.Minute
	lockoutDuration   = 30 * time.Minute
)

// Authenticator defines the interface for authentication backends.
type Authenticator interface {
	Authenticate(username, password string) (string, error)
	ValidateCredentials(username, password string) (string, error)
	ValidateToken(token string) (string, bool)
	InvalidateToken(token string)
}

// UserManager defines the interface for user management operations.
type UserManager interface {
	CreateUser(ctx context.Context, username, password string, isAdmin bool) error
	DeleteUser(ctx context.Context, username string) error
	ListUsers(ctx context.Context) ([]UserInfo, error)
	ChangePassword(ctx context.Context, username, newPassword string) error
	SetAdmin(ctx context.Context, username string, isAdmin bool) error
	IsAdmin(ctx context.Context, username string) (bool, error)
	UserExists(ctx context.Context, username string) (bool, error)
	VerifyUserPassword(ctx context.Context, username, password string) (bool, error)
}

// UserInfo contains metadata about a user.
type UserInfo struct {
	Username     string    `json:"username"`
	CreatedAt    time.Time `json:"created_at"`
	IsAdmin      bool      `json:"is_admin"`
	SessionCount int       `json:"session_count"`
	HasPassword  bool      `json:"has_password"`
}

// failureRecord tracks failed login attempts for rate limiting.
type failureRecord struct {
	Attempts []time.Time
	LockedAt *time.Time
}

// HashPassword produces an argon2id hash suitable for storage in config.
func HashPassword(password string) (string, error) {
	salt := make([]byte, argonSaltLength)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generating salt: %w", err)
	}
	key := argon2.IDKey([]byte(password), salt, argonIterations, argonMemory, argonParallelism, argonKeyLength)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, argonMemory, argonIterations, argonParallelism,
		hex.EncodeToString(salt), hex.EncodeToString(key)), nil
}

// VerifyPassword checks a password against an argon2id hash.
func VerifyPassword(hash, password string) bool {
	// Parse: $argon2id$v=19$m=65536,t=3,p=4$<salt>$<key>
	parts := strings.Split(hash, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false
	}

	var memory uint32
	var iterations uint32
	var parallelism uint8
	_, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &memory, &iterations, &parallelism)
	if err != nil {
		return false
	}

	salt, err := hex.DecodeString(parts[4])
	if err != nil {
		return false
	}
	expectedKey, err := hex.DecodeString(parts[5])
	if err != nil {
		return false
	}

	computedKey := argon2.IDKey([]byte(password), salt, iterations, memory, parallelism, uint32(len(expectedKey)))
	return subtle.ConstantTimeCompare(computedKey, expectedKey) == 1
}

func generateToken() (string, error) {
	b := make([]byte, tokenBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// --- HTTP Handlers ---

type loginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type loginResponse struct {
	Token    string `json:"token"`
	Username string `json:"username"`
	IsAdmin  bool   `json:"is_admin"`
	Message  string `json:"message,omitempty"`
}

// LoginHandler returns an HTTP handler for POST /api/v1/auth/login.
func LoginHandler(store Authenticator, mgr UserManager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}

		// Login is not supported with the rh-identity or openshift-oauth backends.
		if _, ok := store.(*RHIdentityStore); ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "login not supported with rh-identity backend"})
			return
		}
		if _, ok := store.(*OpenShiftOAuthStore); ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "login not supported with openshift-oauth backend"})
			return
		}

		var req loginRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
			return
		}

		token, err := store.Authenticate(req.Username, req.Password)
		if err != nil {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
			return
		}

		resp := loginResponse{
			Token:    token,
			Username: req.Username,
		}
		if mgr != nil {
			if admin, err := mgr.IsAdmin(r.Context(), req.Username); err == nil {
				resp.IsAdmin = admin
			}
		}

		writeJSON(w, http.StatusOK, resp)
	}
}

// resolveTeamID looks up the team to use for the request.
// If X-Alcove-Team header is set, validates the user is a member of that team.
// Otherwise, returns the user's personal team.
func resolveTeamID(ctx context.Context, db *pgxpool.Pool, username string, teamHeader string, isAdmin bool) (string, error) {
	if db == nil {
		return "", nil
	}

	if teamHeader != "" {
		// Validate user is a member of the requested team (or is admin).
		var exists bool
		err := db.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM team_members WHERE team_id = $1 AND username = $2)`,
			teamHeader, username).Scan(&exists)
		if err != nil {
			return "", fmt.Errorf("checking team membership: %w", err)
		}
		if !exists && !isAdmin {
			return "", fmt.Errorf("not a member of team %s", teamHeader)
		}
		return teamHeader, nil
	}

	// Look up personal team.
	var teamID string
	err := db.QueryRow(ctx, `
		SELECT t.id FROM teams t
		JOIN team_members tm ON t.id = tm.team_id
		WHERE tm.username = $1 AND t.is_personal = true
	`, username).Scan(&teamID)
	if err != nil {
		// No personal team yet — this can happen during migration or for new users
		// before their personal team is created. Return empty string.
		return "", nil
	}
	return teamID, nil
}

// AuthMiddleware returns middleware that validates session tokens on
// protected routes. It skips /api/v1/auth/login and /api/v1/health.
// When the auth backend is rh-identity, it reads the X-RH-Identity header
// instead of requiring Bearer tokens.
func AuthMiddleware(store Authenticator, mgr UserManager, db ...*pgxpool.Pool) func(http.Handler) http.Handler {
	// Extract optional db pool for team resolution.
	var dbPool *pgxpool.Pool
	if len(db) > 0 {
		dbPool = db[0]
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Identity headers are set by this middleware from the
			// authenticated user only. Delete any the caller sent so they
			// cannot be read back downstream. X-Alcove-Team is real client
			// input (resolveTeamID validates membership) and is kept.
			for _, h := range []string{
				"X-Alcove-User",
				"X-Alcove-Admin",
				"X-Alcove-Team-ID",
				"X-Alcove-Auth-Error",
				"X-Alcove-Auth-Error-Message",
			} {
				r.Header.Del(h)
			}

			path := r.URL.Path

			// Public and internal routes.
			if path == "/api/v1/auth/login" ||
				path == "/api/v1/health" || path == "/api/v1/system-info" ||
				strings.HasPrefix(path, "/api/v1/internal/") ||
				strings.HasPrefix(path, "/api/v1/webhooks/") ||
				(r.Method == http.MethodPost && isSessionIngestionPath(path)) {
				next.ServeHTTP(w, r)
				return
			}

			// Non-API routes (dashboard static files) are not protected.
			if !strings.HasPrefix(path, "/api/") {
				next.ServeHTTP(w, r)
				return
			}

			// OpenShift OAuth mode: trust the X-Forwarded-User and X-Forwarded-Email headers from OAuth Proxy.
		if oauthStore, ok := store.(*OpenShiftOAuthStore); ok {
			forwardedUser := r.Header.Get("X-Forwarded-User")
			forwardedEmail := r.Header.Get("X-Forwarded-Email")

			if forwardedUser == "" {
				// For /api/v1/auth/me without a header, set error context
				// so the frontend can detect and handle the auth error properly.
				if path == "/api/v1/auth/me" {
					log.Printf("auth: /api/v1/auth/me without X-Forwarded-User — setting error context")
					r.Header.Set("X-Alcove-Auth-Error", "missing X-Forwarded-User header")
					r.Header.Set("X-Alcove-Auth-Error-Message", "Authentication failed: no user header received. Ensure you are accessing Alcove through the OAuth Proxy.")
					next.ServeHTTP(w, r)
					return
				}
				log.Printf("auth: rejected %s %s — missing X-Forwarded-User header", r.Method, path)
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing X-Forwarded-User header"})
				return
			}

			log.Printf("auth: openshift-oauth headers present for %s %s user=%s", r.Method, path, forwardedUser)
			username, err := oauthStore.UpsertUser(r.Context(), forwardedUser, forwardedEmail)
			if err != nil {
				// For /api/v1/auth/me with provisioning failure, set error context
				if path == "/api/v1/auth/me" {
					log.Printf("auth: /api/v1/auth/me user provisioning failed — setting error context: %v", err)
					r.Header.Set("X-Alcove-Auth-Error", "user provisioning failed")
					r.Header.Set("X-Alcove-Auth-Error-Message", "Authentication failed: unable to provision user account. Contact your administrator.")
					next.ServeHTTP(w, r)
					return
				}
				log.Printf("auth: user provisioning failed for %s %s: %v", r.Method, path, err)
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "user provisioning failed"})
				return
			}
			log.Printf("auth: openshift-oauth authenticated user=%s for %s %s", username, r.Method, path)

			r.Header.Set("X-Alcove-User", username)
			// Admin comes from IsAdmin only; an error means not an admin.
			isAdmin := false
			if mgr != nil {
				if admin, err := mgr.IsAdmin(r.Context(), username); err == nil && admin {
					isAdmin = true
					r.Header.Set("X-Alcove-Admin", "true")
				}
			}
			// Resolve team ID.
			teamHeader := r.Header.Get("X-Alcove-Team")
			teamID, err := resolveTeamID(r.Context(), dbPool, username, teamHeader, isAdmin)
			if err != nil {
				log.Printf("auth: team resolution failed for user=%s team=%s: %v (falling back to personal team)", username, teamHeader, err)
				// Fall back to personal team.
				teamID, _ = resolveTeamID(r.Context(), dbPool, username, "", isAdmin)
			}
			if teamID != "" {
				r.Header.Set("X-Alcove-Team-ID", teamID)
			}
			next.ServeHTTP(w, r)
			return
		}

		// RH Identity mode: trust the X-RH-Identity header from Turnpike.
			if rhStore, ok := store.(*RHIdentityStore); ok {
				headerVal := r.Header.Get("X-RH-Identity")
				if headerVal == "" {
					// For /api/v1/auth/me without a header, set error context
					// so the frontend can detect and handle the auth error properly.
					if path == "/api/v1/auth/me" {
						log.Printf("auth: /api/v1/auth/me without X-RH-Identity — setting error context")
						r.Header.Set("X-Alcove-Auth-Error", "missing X-RH-Identity header")
						r.Header.Set("X-Alcove-Auth-Error-Message", "Authentication failed: no identity header received. Ensure you are accessing Alcove through the SSO proxy (Turnpike).")
						next.ServeHTTP(w, r)
						return
					}
					log.Printf("auth: rejected %s %s — missing X-RH-Identity header", r.Method, path)
					writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing X-RH-Identity header"})
					return
				}
				log.Printf("auth: rh-identity header present for %s %s", r.Method, path)
				identity, err := ParseRHIdentity(headerVal)
				if err != nil {
					// For /api/v1/auth/me with malformed header, set error context
					if path == "/api/v1/auth/me" {
						log.Printf("auth: /api/v1/auth/me with invalid X-RH-Identity — setting error context: %v", err)
						r.Header.Set("X-Alcove-Auth-Error", "invalid X-RH-Identity header")
						r.Header.Set("X-Alcove-Auth-Error-Message", "Authentication failed: identity header is malformed. Contact your administrator.")
						next.ServeHTTP(w, r)
						return
					}
					log.Printf("auth: invalid X-RH-Identity for %s %s: %v", r.Method, path, err)
					writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid X-RH-Identity header"})
					return
				}
				var username string

				// Check if this is a TBR identity that needs resolution
				if IsTBRIdentity(identity) {
					tbrID := ExtractTBRIdentity(identity)
					log.Printf("auth: TBR identity detected org_id=%s username=%s", tbrID.OrgID, tbrID.Username)

					// Resolve TBR to SSO user
					resolvedUser, err := rhStore.ResolveTBRToSSO(r.Context(), tbrID.OrgID, tbrID.Username)
					if err != nil {
						// For /api/v1/auth/me with TBR not associated, set error context
						if path == "/api/v1/auth/me" {
							log.Printf("auth: /api/v1/auth/me with unassociated TBR identity — setting error context: %v", err)
							r.Header.Set("X-Alcove-Auth-Error", "TBR identity not associated with any user")
							r.Header.Set("X-Alcove-Auth-Error-Message", "Authentication failed: your Token Based Registry identity is not associated with an SSO account. Visit the Account page to create an association.")
							next.ServeHTTP(w, r)
							return
						}
						log.Printf("auth: TBR identity resolution failed for %s %s: %v", r.Method, path, err)
						writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "TBR identity not associated with any user"})
						return
					}
					username = resolvedUser
					log.Printf("auth: TBR identity resolved to SSO user=%s for %s %s", username, r.Method, path)

					// Update last accessed time (async to avoid blocking the request)
					go func() {
						ctx := context.Background()
						if err := rhStore.UpdateTBRLastAccessed(ctx, tbrID.OrgID, tbrID.Username); err != nil {
							log.Printf("auth: warning - failed to update TBR last accessed for %s %s: %v", tbrID.OrgID, tbrID.Username, err)
						}
					}()
				} else {
					// SAML identity - provision/update user as before
					username, err = rhStore.UpsertUser(r.Context(), identity)
					if err != nil {
						log.Printf("auth: user provisioning failed for %s %s: %v", r.Method, path, err)
						writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "user provisioning failed"})
						return
					}
					log.Printf("auth: SAML identity authenticated user=%s for %s %s", username, r.Method, path)
				}
				r.Header.Set("X-Alcove-User", username)
				// Admin comes from IsAdmin only; an error means not an admin.
				isAdmin := false
				if mgr != nil {
					if admin, err := mgr.IsAdmin(r.Context(), username); err == nil && admin {
						isAdmin = true
						r.Header.Set("X-Alcove-Admin", "true")
					}
				}
				// Resolve team ID.
				teamHeader := r.Header.Get("X-Alcove-Team")
				teamID, err := resolveTeamID(r.Context(), dbPool, username, teamHeader, isAdmin)
				if err != nil {
					log.Printf("auth: team resolution failed for user=%s team=%s: %v (falling back to personal team)", username, teamHeader, err)
					// Fall back to personal team.
					teamID, _ = resolveTeamID(r.Context(), dbPool, username, "", isAdmin)
				}
				if teamID != "" {
					r.Header.Set("X-Alcove-Team-ID", teamID)
				}
				next.ServeHTTP(w, r)
				return
			}

			// Extract authentication from Authorization header or query parameter.
			// Query parameter fallback is needed for SSE (EventSource can't set headers).
			var username string
			var tokenStr string
			authHeader := r.Header.Get("Authorization")

			// Check for Basic Auth first
			if authHeader != "" && strings.HasPrefix(strings.ToLower(authHeader), "basic ") {
				basicAuth := strings.TrimPrefix(authHeader, "Basic ")
				basicAuth = strings.TrimPrefix(basicAuth, "basic ") // case-insensitive

				// Decode base64 credentials
				decoded, err := base64.StdEncoding.DecodeString(basicAuth)
				if err != nil {
					log.Printf("auth: invalid base64 in Basic auth for %s %s", r.Method, path)
					writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid basic auth format"})
					return
				}

				// Split username:password
				parts := strings.SplitN(string(decoded), ":", 2)
				if len(parts) != 2 {
					log.Printf("auth: invalid Basic auth format for %s %s", r.Method, path)
					writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid basic auth format"})
					return
				}

				// Validate credentials
				validatedUser, err := store.ValidateCredentials(parts[0], parts[1])
				if err != nil {
					log.Printf("auth: Basic auth failed for %s %s: %v", r.Method, path, err)
					writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid credentials"})
					return
				}

				username = validatedUser
				log.Printf("auth: Basic auth successful for user=%s %s %s", username, r.Method, path)
			} else if authHeader != "" {
				// Try Bearer token
				parts := strings.SplitN(authHeader, " ", 2)
				if len(parts) == 2 && strings.EqualFold(parts[0], "bearer") {
					tokenStr = parts[1]
				}
			}

			// If no Basic Auth, check for Bearer token or query param
			if username == "" {
				if tokenStr == "" {
					tokenStr = r.URL.Query().Get("token")
				}
				if tokenStr == "" {
					writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing authorization header"})
					return
				}

				var ok bool
				username, ok = store.ValidateToken(tokenStr)
				if !ok {
					writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid or expired token"})
					return
				}
			}

			// Set username in header for downstream handlers.
			r.Header.Set("X-Alcove-User", username)

			// Set admin flag header if user is an admin.
			// Admin comes from IsAdmin only; an error means not an admin.
			isAdmin := false
			if mgr != nil {
				if admin, err := mgr.IsAdmin(context.Background(), username); err == nil && admin {
					isAdmin = true
					r.Header.Set("X-Alcove-Admin", "true")
				}
			}

			// Resolve team ID.
			teamHeader := r.Header.Get("X-Alcove-Team")
			teamID, err := resolveTeamID(r.Context(), dbPool, username, teamHeader, isAdmin)
			if err != nil {
				log.Printf("auth: team resolution failed for user=%s team=%s: %v (falling back to personal team)", username, teamHeader, err)
				// Fall back to personal team.
				teamID, _ = resolveTeamID(r.Context(), dbPool, username, "", isAdmin)
			}
			if teamID != "" {
				r.Header.Set("X-Alcove-Team-ID", teamID)
			}

			next.ServeHTTP(w, r)
		})
	}
}

// MeHandler returns an HTTP handler for GET /api/v1/auth/me.
// The authBackend parameter is included in the response so the frontend
// can adapt its UI (e.g., hide login form for rh-identity).
// For rh-identity mode, if there are authentication errors, they are included
// in the response to help the frontend show appropriate error messages.
func MeHandler(authBackend string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}

		username := r.Header.Get("X-Alcove-User")
		isAdmin := r.Header.Get("X-Alcove-Admin") == "true"
		authError := r.Header.Get("X-Alcove-Auth-Error")
		authErrorMessage := r.Header.Get("X-Alcove-Auth-Error-Message")

		response := map[string]any{
			"username":     username,
			"is_admin":     isAdmin,
			"auth_backend": authBackend,
		}

		// Include error details if present (for rh-identity auth failures)
		if authError != "" {
			response["auth_error"] = authError
			response["auth_error_message"] = authErrorMessage
		}

		writeJSON(w, http.StatusOK, response)
	}
}

// isSessionIngestionPath returns true for Skiff/Gate→Bridge internal POST paths.
// These are authenticated via session tokens, not user tokens.
func isSessionIngestionPath(path string) bool {
	return strings.HasSuffix(path, "/transcript") ||
		strings.HasSuffix(path, "/status") ||
		strings.HasSuffix(path, "/proxy-log") ||
		strings.HasSuffix(path, "/env-snapshot")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}
