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
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alcove-ai/alcove/internal"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Schedule defines a recurring task.
type Schedule struct {
	ID          string              `json:"id"`
	Name        string              `json:"name"`
	Cron        string              `json:"cron"`          // cron expression (5-field: min hour dom month dow)
	Prompt      string              `json:"prompt"`
	Repos       []internal.RepoSpec `json:"repos,omitempty"`
	Provider    string              `json:"provider,omitempty"`
	ScopePreset string              `json:"scope_preset,omitempty"`
	Timeout     int                 `json:"timeout,omitempty"` // seconds
	Enabled     bool                `json:"enabled"`
	LastRun     *time.Time          `json:"last_run,omitempty"`
	NextRun     *time.Time          `json:"next_run,omitempty"`
	CreatedAt   time.Time           `json:"created_at"`
	TeamID      string              `json:"team_id,omitempty"`
	Debug       bool                `json:"debug,omitempty"`
	Source      string              `json:"source,omitempty"`
	SourceKey   string              `json:"source_key,omitempty"`
	TriggerType  string              `json:"trigger_type,omitempty"`
	EventConfig  *EventTrigger       `json:"event_config,omitempty"`
	RepoDisabled bool                `json:"repo_disabled"`
}

// CronExpr represents a parsed 5-field cron expression.
type CronExpr struct {
	minutes    []int // 0-59
	hours      []int // 0-23
	daysOfMonth []int // 1-31
	months     []int // 1-12
	daysOfWeek []int // 0-6 (0=Sunday)
}

// ParseCron parses a 5-field cron expression (minute hour day-of-month month day-of-week).
// Supported syntax: exact values, wildcards (*), step values (*/5), ranges (1-5), lists (1,3,5).
func ParseCron(expr string) (*CronExpr, error) {
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return nil, fmt.Errorf("cron expression must have 5 fields, got %d", len(fields))
	}

	minutes, err := parseField(fields[0], 0, 59)
	if err != nil {
		return nil, fmt.Errorf("minute field: %w", err)
	}
	hours, err := parseField(fields[1], 0, 23)
	if err != nil {
		return nil, fmt.Errorf("hour field: %w", err)
	}
	daysOfMonth, err := parseField(fields[2], 1, 31)
	if err != nil {
		return nil, fmt.Errorf("day-of-month field: %w", err)
	}
	months, err := parseField(fields[3], 1, 12)
	if err != nil {
		return nil, fmt.Errorf("month field: %w", err)
	}
	daysOfWeek, err := parseField(fields[4], 0, 6)
	if err != nil {
		return nil, fmt.Errorf("day-of-week field: %w", err)
	}

	return &CronExpr{
		minutes:     minutes,
		hours:       hours,
		daysOfMonth: daysOfMonth,
		months:      months,
		daysOfWeek:  daysOfWeek,
	}, nil
}

// parseField parses a single cron field into a sorted slice of valid values.
func parseField(field string, min, max int) ([]int, error) {
	var result []int
	parts := strings.Split(field, ",")
	for _, part := range parts {
		vals, err := parsePart(part, min, max)
		if err != nil {
			return nil, err
		}
		result = append(result, vals...)
	}

	// Deduplicate and sort.
	seen := make(map[int]bool)
	unique := result[:0]
	for _, v := range result {
		if !seen[v] {
			seen[v] = true
			unique = append(unique, v)
		}
	}

	// Simple insertion sort (fields are small).
	for i := 1; i < len(unique); i++ {
		for j := i; j > 0 && unique[j] < unique[j-1]; j-- {
			unique[j], unique[j-1] = unique[j-1], unique[j]
		}
	}

	if len(unique) == 0 {
		return nil, fmt.Errorf("field %q produced no values", field)
	}

	return unique, nil
}

// parsePart handles a single part of a cron field: *, */N, N-M, N-M/S, or N.
func parsePart(part string, min, max int) ([]int, error) {
	// Handle step: */N or N-M/S
	step := 1
	if idx := strings.Index(part, "/"); idx >= 0 {
		s, err := strconv.Atoi(part[idx+1:])
		if err != nil || s <= 0 {
			return nil, fmt.Errorf("invalid step in %q", part)
		}
		step = s
		part = part[:idx]
	}

	var lo, hi int
	if part == "*" {
		lo, hi = min, max
	} else if idx := strings.Index(part, "-"); idx >= 0 {
		var err error
		lo, err = strconv.Atoi(part[:idx])
		if err != nil {
			return nil, fmt.Errorf("invalid range start in %q", part)
		}
		hi, err = strconv.Atoi(part[idx+1:])
		if err != nil {
			return nil, fmt.Errorf("invalid range end in %q", part)
		}
		if lo < min || hi > max || lo > hi {
			return nil, fmt.Errorf("range %d-%d out of bounds [%d, %d]", lo, hi, min, max)
		}
	} else {
		v, err := strconv.Atoi(part)
		if err != nil {
			return nil, fmt.Errorf("invalid value %q", part)
		}
		if v < min || v > max {
			return nil, fmt.Errorf("value %d out of bounds [%d, %d]", v, min, max)
		}
		if step == 1 {
			return []int{v}, nil
		}
		lo, hi = v, max
	}

	var vals []int
	for i := lo; i <= hi; i += step {
		vals = append(vals, i)
	}
	return vals, nil
}

// Next returns the next time after `after` that matches the cron expression.
func (c *CronExpr) Next(after time.Time) time.Time {
	// Start from the next minute.
	t := after.Truncate(time.Minute).Add(time.Minute)

	// Search up to 4 years (covers all cron cycles including leap years).
	limit := t.Add(4 * 365 * 24 * time.Hour)

	for t.Before(limit) {
		if !contains(c.months, int(t.Month())) {
			// Advance to the first day of the next month.
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, t.Location())
			continue
		}
		if !contains(c.daysOfMonth, t.Day()) || !contains(c.daysOfWeek, int(t.Weekday())) {
			// Advance to the next day.
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, t.Location())
			continue
		}
		if !contains(c.hours, t.Hour()) {
			// Advance to the next hour.
			t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour()+1, 0, 0, 0, t.Location())
			continue
		}
		if !contains(c.minutes, t.Minute()) {
			// Advance by one minute.
			t = t.Add(time.Minute)
			continue
		}
		return t
	}

	// Should not happen for valid cron expressions, but return zero time as fallback.
	return time.Time{}
}

func contains(vals []int, v int) bool {
	for _, x := range vals {
		if x == v {
			return true
		}
	}
	return false
}

// taskDispatcher is the dispatch surface the scheduler needs; *Dispatcher
// implements it. An interface so tests can count dispatches without a
// running NATS or runtime.
type taskDispatcher interface {
	DispatchTask(ctx context.Context, req TaskRequest, submitter string, teamID ...string) (*internal.Session, error)
}

// Scheduler runs recurring tasks based on cron schedules stored in PostgreSQL
// and polls GitHub Events API for event-triggered schedules.
type Scheduler struct {
	db            *pgxpool.Pool
	dispatcher    taskDispatcher
	cfg           *Config
	defStore      *AgentDefStore
	settingsStore *SettingsStore
	poller        *GitHubPoller
	stopCh        chan struct{}
	wg            sync.WaitGroup
}

// SetWorkflowEngine attaches a WorkflowEngine to the scheduler's poller so that
// workflow-type schedules are dispatched through the workflow engine.
func (s *Scheduler) SetWorkflowEngine(we *WorkflowEngine) {
	s.poller.workflowEngine = we
}

// NewScheduler creates a Scheduler with the given dependencies.
func NewScheduler(db *pgxpool.Pool, dispatcher *Dispatcher, cfg *Config, credStore *CredentialStore, defStore *AgentDefStore, settingsStore *SettingsStore) *Scheduler {
	return &Scheduler{
		db:            db,
		dispatcher:    dispatcher,
		cfg:           cfg,
		defStore:      defStore,
		settingsStore: settingsStore,
		poller: &GitHubPoller{
			db:         db,
			dispatcher: dispatcher,
			credStore:  credStore,
			defStore:   defStore,
			client:     &http.Client{Timeout: 30 * time.Second},
		},
		stopCh: make(chan struct{}),
	}
}

// Start begins the scheduler loop in a background goroutine. It checks for
// due schedules every 60 seconds and dispatches tasks accordingly.
func (s *Scheduler) Start(ctx context.Context) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()

		// Clear stale GitHub poll ETags on startup. After a deployment or
		// restart, the stored ETag may cause permanent 304 responses from
		// GitHub's CDN. Clearing forces a fresh full poll on the first tick.
		// The first-poll skip logic (no lastEventID) prevents duplicate dispatches.
		_, _ = s.db.Exec(ctx, `UPDATE github_poll_state SET etag = ''`)
		log.Printf("scheduler: cleared GitHub poll ETags on startup")

		// Run immediately on start, then every tick.
		s.tick(ctx)

		for {
			select {
			case <-ticker.C:
				s.tick(ctx)
			case <-s.stopCh:
				return
			case <-ctx.Done():
				return
			}
		}
	}()
}

// Stop signals the scheduler goroutine to stop and waits for it to finish.
func (s *Scheduler) Stop() {
	close(s.stopCh)
	s.wg.Wait()
}

// tick queries enabled schedules and dispatches any that are due.
func (s *Scheduler) tick(ctx context.Context) {
	// Check system mode — skip dispatch when paused.
	if mode, _ := s.settingsStore.GetSystemMode(ctx); mode == "paused" {
		return
	}

	now := time.Now().UTC()

	rows, err := s.db.Query(ctx, `
		SELECT id, name, cron, prompt, repos, provider, scope_preset, timeout, enabled, last_run, next_run, created_at, team_id, debug, source, source_key, trigger_type, event_config
		FROM schedules
		WHERE enabled = true AND next_run <= $1
		  AND COALESCE(trigger_type, 'cron') IN ('cron', 'cron-and-event')
	`, now)
	if err != nil {
		log.Printf("scheduler: error querying schedules: %v", err)
		return
	}
	defer rows.Close()

	var due []Schedule
	for rows.Next() {
		var sched Schedule
		var reposJSON []byte
		var source, sourceKey, triggerType *string
		var eventConfigJSON []byte
		if err := rows.Scan(
			&sched.ID, &sched.Name, &sched.Cron, &sched.Prompt,
			&reposJSON, &sched.Provider, &sched.ScopePreset, &sched.Timeout,
			&sched.Enabled, &sched.LastRun, &sched.NextRun, &sched.CreatedAt, &sched.TeamID, &sched.Debug,
			&source, &sourceKey, &triggerType, &eventConfigJSON,
		); err != nil {
			log.Printf("scheduler: error scanning schedule row: %v", err)
			continue
		}
		if reposJSON != nil {
			_ = json.Unmarshal(reposJSON, &sched.Repos)
		}
		if source != nil {
			sched.Source = *source
		}
		if sourceKey != nil {
			sched.SourceKey = *sourceKey
		}
		if triggerType != nil {
			sched.TriggerType = *triggerType
		}
		if eventConfigJSON != nil {
			var ec EventTrigger
			if json.Unmarshal(eventConfigJSON, &ec) == nil {
				sched.EventConfig = &ec
			}
		}
		due = append(due, sched)
	}
	if err := rows.Err(); err != nil {
		log.Printf("scheduler: error iterating schedule rows: %v", err)
		return
	}

	for _, sched := range due {
		if sched.NextRun == nil {
			continue
		}

		cronExpr, err := ParseCron(sched.Cron)
		if err != nil {
			log.Printf("scheduler: error parsing cron for schedule %s: %v", sched.ID, err)
			continue
		}
		nextRun := cronExpr.Next(now)

		// Claim the slot before dispatching. The UPDATE succeeds for exactly
		// one caller: it moves next_run off the value this tick read, so any
		// other tick that read the same due slot (a second Bridge pod alive
		// during a rolling replacement, or this same Bridge's next tick racing
		// a slow dispatch) finds next_run changed and its own claim fails.
		// Without the claim, dispatch happened first and next_run moved only
		// afterwards, so every overlap dispatched the slot twice and a Bridge
		// that died between dispatch and update ran the slot again on
		// restart.
		tag, err := s.db.Exec(ctx, `
			UPDATE schedules SET next_run = $1
			WHERE id = $2 AND next_run = $3
		`, nextRun, sched.ID, *sched.NextRun)
		if err != nil {
			log.Printf("scheduler: error claiming schedule %s: %v", sched.ID, err)
			continue
		}
		if tag.RowsAffected() == 0 {
			log.Printf("scheduler: schedule %s (%s) claimed by another tick, skipping", sched.Name, sched.ID)
			continue
		}

		log.Printf("scheduler: dispatching schedule %s (%s)", sched.Name, sched.ID)

		var req TaskRequest

		// For YAML-sourced schedules (from agent definitions), load the full
		// agent definition to get all fields (direct_outbound, enforcement_mode,
		// profiles, plugins, credentials, dev_container, etc.).
		if sched.Source == "yaml" && sched.SourceKey != "" {
			def, err := s.defStore.GetAgentDefinitionBySourceKey(ctx, sched.SourceKey, sched.TeamID)
			if err == nil {
				req = def.ToTaskRequest()
			} else {
				log.Printf("scheduler: agent definition not found for source_key %s, using schedule fields", sched.SourceKey)
			}
		}

		// Override/set fields from the schedule row (these are always authoritative).
		if sched.Prompt != "" {
			req.Prompt = sched.Prompt
		}
		if len(sched.Repos) > 0 {
			req.Repos = sched.Repos
		}
		if sched.Provider != "" {
			req.Provider = sched.Provider
		}
		if sched.Timeout > 0 {
			req.Timeout = sched.Timeout
		}
		req.Debug = sched.Debug
		req.TaskName = sched.Name
		req.TriggerType = "cron"

		if _, err := s.dispatcher.DispatchTask(ctx, req, "scheduler", sched.TeamID); err != nil {
			log.Printf("scheduler: error dispatching schedule %s: %v", sched.ID, err)
			// Give the slot back so the next tick retries it, as before the
			// claim: only this tick could have claimed it, so only this tick
			// un-claims it.
			if _, err := s.db.Exec(ctx, `
				UPDATE schedules SET next_run = $1
				WHERE id = $2 AND next_run = $3
			`, *sched.NextRun, sched.ID, nextRun); err != nil {
				log.Printf("scheduler: error un-claiming schedule %s: %v", sched.ID, err)
			}
			continue
		}

		// Record the successful run. next_run was already advanced by the
		// claim; last_run is bookkeeping.
		_, err = s.db.Exec(ctx, `
			UPDATE schedules SET last_run = $1 WHERE id = $2
		`, now, sched.ID)
		if err != nil {
			log.Printf("scheduler: error updating schedule %s: %v", sched.ID, err)
		}
	}

	// Poll GitHub Events API for polling-mode event schedules.
	s.poller.PollAll(ctx)
}

// CreateSchedule inserts a new schedule into the database. It generates a UUID
// if sched.ID is empty, validates the cron expression, computes the initial
// next_run, and sets created_at.
func (s *Scheduler) CreateSchedule(ctx context.Context, sched *Schedule, teamID string) error {
	if sched.ID == "" {
		sched.ID = uuid.New().String()
	}

	// Determine trigger type.
	triggerType := sched.TriggerType
	if triggerType == "" {
		triggerType = "cron"
	}

	// Cron is required for cron and cron-and-event types, optional for event-only.
	if triggerType == "event" {
		// Event-only schedules don't need cron or next_run.
		now := time.Now().UTC()
		sched.CreatedAt = now
		sched.TeamID = teamID
	} else {
		cronExpr, err := ParseCron(sched.Cron)
		if err != nil {
			return fmt.Errorf("invalid cron expression: %w", err)
		}

		now := time.Now().UTC()
		sched.CreatedAt = now
		sched.TeamID = teamID
		nextRun := cronExpr.Next(now)
		sched.NextRun = &nextRun
	}

	source := sched.Source
	if source == "" {
		source = "manual"
	}

	var eventConfigJSON []byte
	if sched.EventConfig != nil {
		var err error
		eventConfigJSON, err = json.Marshal(sched.EventConfig)
		if err != nil {
			return fmt.Errorf("marshaling event config: %w", err)
		}
	}

	var reposJSON []byte
	if len(sched.Repos) > 0 {
		reposJSON, _ = json.Marshal(sched.Repos)
	}

	_, err := s.db.Exec(ctx, `
		INSERT INTO schedules (id, name, cron, prompt, repos, provider, scope_preset, timeout, enabled, next_run, created_at, team_id, debug, source, source_key, trigger_type, event_config)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)
	`, sched.ID, sched.Name, sched.Cron, sched.Prompt, reposJSON, sched.Provider,
		sched.ScopePreset, sched.Timeout, sched.Enabled, sched.NextRun, sched.CreatedAt, teamID, sched.Debug,
		source, nilIfEmptySched(sched.SourceKey), triggerType, eventConfigJSON)
	if err != nil {
		return fmt.Errorf("inserting schedule: %w", err)
	}

	return nil
}

// ListSchedules returns schedules from the database.
// If owner is non-empty, only schedules belonging to that owner are returned.
func (s *Scheduler) ListSchedules(ctx context.Context, teamID string) ([]Schedule, error) {
	query := `SELECT id, name, cron, prompt, repos, provider, scope_preset, timeout, enabled, last_run, next_run, created_at, team_id, debug, source, source_key, trigger_type, event_config
		FROM schedules`
	args := []any{}
	if teamID != "" {
		query += ` WHERE team_id = $1`
		args = append(args, teamID)
	}
	query += ` ORDER BY created_at DESC`

	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("querying schedules: %w", err)
	}
	defer rows.Close()

	var schedules []Schedule
	for rows.Next() {
		var sched Schedule
		var reposJSON []byte
		var source, sourceKey, triggerType *string
		var eventConfigJSON []byte
		if err := rows.Scan(
			&sched.ID, &sched.Name, &sched.Cron, &sched.Prompt,
			&reposJSON, &sched.Provider, &sched.ScopePreset, &sched.Timeout,
			&sched.Enabled, &sched.LastRun, &sched.NextRun, &sched.CreatedAt, &sched.TeamID, &sched.Debug,
			&source, &sourceKey, &triggerType, &eventConfigJSON,
		); err != nil {
			return nil, fmt.Errorf("scanning schedule: %w", err)
		}
		if reposJSON != nil {
			_ = json.Unmarshal(reposJSON, &sched.Repos)
		}
		if source != nil {
			sched.Source = *source
		}
		if sourceKey != nil {
			sched.SourceKey = *sourceKey
		}
		if triggerType != nil {
			sched.TriggerType = *triggerType
		}
		if eventConfigJSON != nil {
			var ec EventTrigger
			if json.Unmarshal(eventConfigJSON, &ec) == nil {
				sched.EventConfig = &ec
			}
		}
		schedules = append(schedules, sched)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating schedules: %w", err)
	}

	return schedules, nil
}

// GetSchedule retrieves a single schedule by ID.
// If owner is non-empty, only returns the schedule if it belongs to that owner.
func (s *Scheduler) GetSchedule(ctx context.Context, id, teamID string) (*Schedule, error) {
	query := `SELECT id, name, cron, prompt, repos, provider, scope_preset, timeout, enabled, last_run, next_run, created_at, team_id, debug, source, source_key, trigger_type, event_config
		FROM schedules WHERE id = $1`
	args := []any{id}
	if teamID != "" {
		query += ` AND team_id = $2`
		args = append(args, teamID)
	}

	var sched Schedule
	var reposJSON []byte
	var source, sourceKey, triggerType *string
	var eventConfigJSON []byte
	err := s.db.QueryRow(ctx, query, args...).Scan(
		&sched.ID, &sched.Name, &sched.Cron, &sched.Prompt,
		&reposJSON, &sched.Provider, &sched.ScopePreset, &sched.Timeout,
		&sched.Enabled, &sched.LastRun, &sched.NextRun, &sched.CreatedAt, &sched.TeamID, &sched.Debug,
		&source, &sourceKey, &triggerType, &eventConfigJSON,
	)
	if err != nil {
		return nil, fmt.Errorf("querying schedule %s: %w", id, err)
	}
	if reposJSON != nil {
		_ = json.Unmarshal(reposJSON, &sched.Repos)
	}
	if source != nil {
		sched.Source = *source
	}
	if sourceKey != nil {
		sched.SourceKey = *sourceKey
	}
	if triggerType != nil {
		sched.TriggerType = *triggerType
	}
	if eventConfigJSON != nil {
		var ec EventTrigger
		if json.Unmarshal(eventConfigJSON, &ec) == nil {
			sched.EventConfig = &ec
		}
	}
	return &sched, nil
}

// UpdateSchedule updates an existing schedule in the database. If the cron
// expression has changed, it recomputes next_run.
// If owner is non-empty, only updates the schedule if it belongs to that owner.
func (s *Scheduler) UpdateSchedule(ctx context.Context, sched *Schedule, teamID string) error {
	triggerType := sched.TriggerType
	if triggerType == "" {
		triggerType = "cron"
	}

	// Event-only schedules don't need cron validation.
	if triggerType != "event" {
		cronExpr, err := ParseCron(sched.Cron)
		if err != nil {
			return fmt.Errorf("invalid cron expression: %w", err)
		}
		now := time.Now().UTC()
		nextRun := cronExpr.Next(now)
		sched.NextRun = &nextRun
	}

	var eventConfigJSON []byte
	if sched.EventConfig != nil {
		var err error
		eventConfigJSON, err = json.Marshal(sched.EventConfig)
		if err != nil {
			return fmt.Errorf("marshaling event config: %w", err)
		}
	}

	var reposJSON []byte
	if len(sched.Repos) > 0 {
		reposJSON, _ = json.Marshal(sched.Repos)
	}

	query := `UPDATE schedules
		SET name = $1, cron = $2, prompt = $3, repos = $4, provider = $5,
		    scope_preset = $6, timeout = $7, enabled = $8, next_run = $9, debug = $10,
		    trigger_type = $11, event_config = $12
		WHERE id = $13`
	args := []any{sched.Name, sched.Cron, sched.Prompt, reposJSON, sched.Provider,
		sched.ScopePreset, sched.Timeout, sched.Enabled, sched.NextRun, sched.Debug,
		triggerType, eventConfigJSON, sched.ID}
	if teamID != "" {
		query += ` AND team_id = $14`
		args = append(args, teamID)
	}

	_, err := s.db.Exec(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("updating schedule: %w", err)
	}

	return nil
}

// DeleteSchedule removes a schedule from the database.
// If owner is non-empty, only deletes the schedule if it belongs to that owner.
func (s *Scheduler) DeleteSchedule(ctx context.Context, id, teamID string) error {
	query := `DELETE FROM schedules WHERE id = $1`
	args := []any{id}
	if teamID != "" {
		query += ` AND team_id = $2`
		args = append(args, teamID)
	}

	_, err := s.db.Exec(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("deleting schedule %s: %w", id, err)
	}
	return nil
}

// EnableSchedule sets the enabled flag for a schedule. When enabling, it
// recomputes next_run from the current time.
// If owner is non-empty, only updates the schedule if it belongs to that owner.
func (s *Scheduler) EnableSchedule(ctx context.Context, id string, enabled bool, teamID string) error {
	if enabled {
		// Recompute next_run when enabling (only for cron-based schedules).
		sched, err := s.GetSchedule(ctx, id, teamID)
		if err != nil {
			return err
		}

		// Event-only schedules don't need next_run.
		if sched.TriggerType == "event" {
			query := `UPDATE schedules SET enabled = $1 WHERE id = $2`
			args := []any{enabled, id}
			if teamID != "" {
				query += ` AND team_id = $3`
				args = append(args, teamID)
			}
			_, err = s.db.Exec(ctx, query, args...)
			if err != nil {
				return fmt.Errorf("enabling schedule %s: %w", id, err)
			}
			return nil
		}

		cronExpr, err := ParseCron(sched.Cron)
		if err != nil {
			return fmt.Errorf("invalid cron expression: %w", err)
		}
		now := time.Now().UTC()
		nextRun := cronExpr.Next(now)
		query := `UPDATE schedules SET enabled = $1, next_run = $2 WHERE id = $3`
		args := []any{enabled, nextRun, id}
		if teamID != "" {
			query += ` AND team_id = $4`
			args = append(args, teamID)
		}
		_, err = s.db.Exec(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("enabling schedule %s: %w", id, err)
		}
		return nil
	}

	query := `UPDATE schedules SET enabled = $1 WHERE id = $2`
	args := []any{enabled, id}
	if teamID != "" {
		query += ` AND team_id = $3`
		args = append(args, teamID)
	}
	_, err := s.db.Exec(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("updating schedule %s enabled state: %w", id, err)
	}
	return nil
}

// nilIfEmptySched returns nil if the string is empty, otherwise a pointer to it.
func nilIfEmptySched(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
