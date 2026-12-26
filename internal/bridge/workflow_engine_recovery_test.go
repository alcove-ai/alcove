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
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// getWorkflowEngineTestDB returns a database for the workflow engine's
// database-backed tests. It prefers MIGRATION_COMPAT_DSN, which CI sets
// up as a fully migrated throwaway database for the migration checks, so
// these tests actually run there. If that DSN is unset or unreachable the
// tests fall back to the getTestDB URLs and skip when nothing listens
// (a plain go test run, or a branch without the CI service).
func getWorkflowEngineTestDB(t *testing.T) *pgxpool.Pool {
	t.Helper()

	if dsn := os.Getenv("MIGRATION_COMPAT_DSN"); dsn != "" {
		pool, err := pgxpool.New(context.Background(), dsn)
		if err != nil {
			t.Logf("MIGRATION_COMPAT_DSN set but unusable (%v); falling back", err)
		} else if err := pool.Ping(context.Background()); err != nil {
			pool.Close()
			t.Logf("MIGRATION_COMPAT_DSN unreachable (%v); falling back", err)
		} else {
			return pool
		}
	}

	return getTestDB(t)
}

// TestGetStepStatusMissingRowIsPending pins the contract recovery relies
// on: a step that was never dispatched has no workflow_run_steps row and
// must read as pending, not as an error.
func TestGetStepStatusMissingRowIsPending(t *testing.T) {
	db := getWorkflowEngineTestDB(t)
	defer db.Close()

	we := &WorkflowEngine{db: db}
	status, err := we.getStepStatus(context.Background(), uuid.New().String(), "never-dispatched")
	if err != nil {
		t.Fatalf("getStepStatus on a missing row: %v", err)
	}
	if status != "pending" {
		t.Fatalf("getStepStatus on a missing row = %q, want pending", status)
	}
}

// TestResumeWorkflowRunToleratesMissingStepRows reproduces a restart
// mid-run: one step is running and the steps after it have not started,
// so they have no rows. Before the fix, recovery hit the first missing
// row and stopped resuming the whole run with an error.
func TestResumeWorkflowRunToleratesMissingStepRows(t *testing.T) {
	db := getWorkflowEngineTestDB(t)
	defer db.Close()
	ctx := context.Background()

	teamID := uuid.New().String()
	workflowID := uuid.New().String()
	runID := uuid.New().String()

	workflow := WorkflowDefinition{
		Name:   "recovery-missing-rows",
		TeamID: teamID,
		Workflow: []WorkflowStep{
			{ID: "implement", Agent: "dev"},
			{ID: "review", Agent: "reviewer", Depends: "implement.Succeeded"},
			{ID: "merge", Type: "bridge", Action: "merge-pr", Depends: "review.Succeeded"},
		},
	}
	parsed, err := json.Marshal(workflow)
	if err != nil {
		t.Fatalf("marshaling workflow definition: %v", err)
	}

	if _, err := db.Exec(ctx, `
		INSERT INTO teams (id, name, is_personal, created_at)
		VALUES ($1, 'Recovery Test Team', false, NOW())
		ON CONFLICT (id) DO NOTHING
	`, teamID); err != nil {
		t.Fatalf("creating team: %v", err)
	}
	if _, err := db.Exec(ctx, `
		INSERT INTO workflows (id, name, team_id, source_key, parsed, definition, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $5, NOW(), NOW())
		ON CONFLICT (id) DO NOTHING
	`, workflowID, workflow.Name, teamID, "recovery/"+workflowID, parsed); err != nil {
		t.Fatalf("creating workflow: %v", err)
	}
	if _, err := db.Exec(ctx, `
		INSERT INTO workflow_runs (id, workflow_id, status, trigger_type, trigger_ref, current_step, step_outputs, team_id, created_at)
		VALUES ($1, $2, 'running', 'manual', 'recovery-test', 'implement', '{}', $3, NOW())
	`, runID, workflowID, teamID); err != nil {
		t.Fatalf("creating workflow run: %v", err)
	}

	// Only the first step ever started; review and merge have no rows,
	// the shape a restart leaves behind.
	if _, err := db.Exec(ctx, `
		INSERT INTO workflow_run_steps (id, run_id, step_id, status, iteration, retry_count)
		VALUES ($1, $2, 'implement', 'running', 0, 0)
	`, uuid.New().String(), runID); err != nil {
		t.Fatalf("creating running step: %v", err)
	}

	run := &WorkflowRun{
		ID:          runID,
		WorkflowID:  workflowID,
		Status:      "running",
		TriggerType: "manual",
		TriggerRef:  "recovery-test",
		TeamID:      teamID,
		StepOutputs: map[string]interface{}{},
	}

	we := &WorkflowEngine{db: db}
	if err := we.resumeWorkflowRun(ctx, run); err != nil {
		t.Fatalf("recovery must tolerate steps with no row: %v", err)
	}

	// The run must still be running: its running step is untouched and
	// recovery did not mark anything completed or failed.
	var status string
	if err := db.QueryRow(ctx, `SELECT status FROM workflow_runs WHERE id = $1`, runID).Scan(&status); err != nil {
		t.Fatalf("reading run status back: %v", err)
	}
	if status != "running" {
		t.Fatalf("run status after recovery = %q, want running", status)
	}

	// And the steps without rows must not have gained rows: recovery
	// evaluates them but does not dispatch anything whose dependencies
	// are unmet.
	var rows int
	if err := db.QueryRow(ctx, `SELECT COUNT(*) FROM workflow_run_steps WHERE run_id = $1`, runID).Scan(&rows); err != nil {
		t.Fatalf("counting step rows: %v", err)
	}
	if rows != 1 {
		t.Fatalf("recovery created step rows: %d rows, want 1", rows)
	}
}

// recoverySteps is the two-step implement/review chain the recovery
// tests share.
func recoverySteps() []WorkflowStep {
	return []WorkflowStep{
		{ID: "implement", Agent: "dev"},
		{ID: "review", Agent: "reviewer", Depends: "implement.Succeeded"},
	}
}

// insertRecoveryFixture creates a team, a workflow with the given steps,
// a running workflow run created at createdAt, and one recorded step in
// the given status with the given timestamps and optional session.
// It returns the run, ready to be recovered.
func insertRecoveryFixture(t *testing.T, db *pgxpool.Pool, steps []WorkflowStep, stepStatus string, stepStartedAt, stepFinishedAt, createdAt *time.Time, sessionID *string) *WorkflowRun {
	t.Helper()
	ctx := context.Background()

	teamID := uuid.New().String()
	workflowID := uuid.New().String()
	runID := uuid.New().String()

	workflow := WorkflowDefinition{
		Name:   "recovery-staleness",
		TeamID: teamID,
		Workflow: steps,
	}
	parsed, err := json.Marshal(workflow)
	if err != nil {
		t.Fatalf("marshaling workflow definition: %v", err)
	}

	if _, err := db.Exec(ctx, `
		INSERT INTO teams (id, name, is_personal, created_at)
		VALUES ($1, 'Recovery Fixture Team', false, NOW())
		ON CONFLICT (id) DO NOTHING
	`, teamID); err != nil {
		t.Fatalf("creating team: %v", err)
	}
	if _, err := db.Exec(ctx, `
		INSERT INTO workflows (id, name, team_id, source_key, parsed, definition, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $5, NOW(), NOW())
		ON CONFLICT (id) DO NOTHING
	`, workflowID, workflow.Name, teamID, "recovery/"+workflowID, parsed); err != nil {
		t.Fatalf("creating workflow: %v", err)
	}
	if _, err := db.Exec(ctx, `
		INSERT INTO workflow_runs (id, workflow_id, status, trigger_type, trigger_ref, current_step, step_outputs, team_id, created_at, started_at)
		VALUES ($1, $2, 'running', 'manual', 'recovery-test', 'implement', '{}', $3, $4, $4)
	`, runID, workflowID, teamID, createdAt); err != nil {
		t.Fatalf("creating workflow run: %v", err)
	}
	if _, err := db.Exec(ctx, `
		INSERT INTO workflow_run_steps (id, run_id, step_id, session_id, status, started_at, finished_at, iteration, retry_count)
		VALUES ($1, $2, 'implement', $3, $4, $5, $6, 0, 0)
	`, uuid.New().String(), runID, sessionID, stepStatus, stepStartedAt, stepFinishedAt); err != nil {
		t.Fatalf("creating step: %v", err)
	}

	return &WorkflowRun{
		ID:          runID,
		WorkflowID:  workflowID,
		Status:      "running",
		TriggerType: "manual",
		TriggerRef:  "recovery-test",
		TeamID:      teamID,
		StepOutputs: map[string]interface{}{},
	}
}

// runStatus reads a run's status back from the database.
func runStatus(t *testing.T, db *pgxpool.Pool, runID string) string {
	t.Helper()
	var status string
	if err := db.QueryRow(context.Background(), `SELECT status FROM workflow_runs WHERE id = $1`, runID).Scan(&status); err != nil {
		t.Fatalf("reading run status: %v", err)
	}
	return status
}

// TestRecoveryMarksStaleRunFailed: a run whose only activity is days old
// and that waits on nobody is marked failed and nothing is dispatched.
func TestRecoveryMarksStaleRunFailed(t *testing.T) {
	db := getWorkflowEngineTestDB(t)
	defer db.Close()

	// Postgres keeps timestamps to the microsecond; truncate so the
	// comparison with the value read back does not depend on nanoseconds.
	old := time.Now().UTC().Add(-72 * time.Hour).Truncate(time.Microsecond)
	run := insertRecoveryFixture(t, db, recoverySteps(), "running", &old, nil, &old, nil)

	we := &WorkflowEngine{db: db}
	if we.recoverRun(context.Background(), run) {
		t.Fatal("recoverRun reported a stale run as recovered")
	}
	if got := runStatus(t, db, run.ID); got != "failed" {
		t.Fatalf("stale run status after recovery = %q, want failed", got)
	}
	// Marking a run failed must not wipe the record of when it started.
	var startedAt time.Time
	if err := db.QueryRow(context.Background(), `SELECT started_at FROM workflow_runs WHERE id = $1`, run.ID).Scan(&startedAt); err != nil {
		t.Fatalf("reading run started_at back: %v", err)
	}
	if !startedAt.Equal(old) {
		t.Fatalf("run started_at after being marked failed = %v, want the original %v", startedAt, old)
	}
	var rows int
	if err := db.QueryRow(context.Background(), `SELECT COUNT(*) FROM workflow_run_steps WHERE run_id = $1`, run.ID).Scan(&rows); err != nil {
		t.Fatalf("counting step rows: %v", err)
	}
	if rows != 1 {
		t.Fatalf("stale recovery created step rows: %d, want 1", rows)
	}
}

// TestRecoveryLeavesApprovalRunsAlone: a run waiting for a person at an
// approval step is never stale, however old it is.
func TestRecoveryLeavesApprovalRunsAlone(t *testing.T) {
	db := getWorkflowEngineTestDB(t)
	defer db.Close()

	old := time.Now().UTC().Add(-72 * time.Hour)
	run := insertRecoveryFixture(t, db, recoverySteps(), "awaiting_approval", &old, nil, &old, nil)

	we := &WorkflowEngine{db: db}
	stale, err := we.runIsStaleForRecovery(context.Background(), run.ID)
	if err != nil {
		t.Fatalf("runIsStaleForRecovery on an approval run: %v", err)
	}
	if stale {
		t.Fatal("runIsStaleForRecovery reported an approval-waiting run as stale")
	}
}

// TestRecoveryLeavesLiveSessionRunsAlone: a run with a step whose session
// is still really running is never stale, however old it is.
func TestRecoveryLeavesLiveSessionRunsAlone(t *testing.T) {
	db := getWorkflowEngineTestDB(t)
	defer db.Close()
	ctx := context.Background()

	old := time.Now().UTC().Add(-72 * time.Hour)
	sessionID := uuid.New().String()
	run := insertRecoveryFixture(t, db, recoverySteps(), "running", &old, nil, &old, &sessionID)

	if _, err := db.Exec(ctx, `
		INSERT INTO sessions (id, task_id, team_id, submitter, prompt, provider, started_at, outcome)
		VALUES ($1, $2, $3, 'recovery-test', 'recovery test session', 'test', NOW(), 'running')
	`, sessionID, uuid.New().String(), run.TeamID); err != nil {
		t.Fatalf("creating session: %v", err)
	}

	we := &WorkflowEngine{db: db}
	stale, err := we.runIsStaleForRecovery(ctx, run.ID)
	if err != nil {
		t.Fatalf("runIsStaleForRecovery on a live-session run: %v", err)
	}
	if stale {
		t.Fatal("runIsStaleForRecovery reported a live-session run as stale")
	}
}

// TestRecoveryCompletesStepWhoseSessionEnded: a running step whose session
// already finished while the bridge was down must be completed by
// resumeWorkflowRun, not left running forever.
func TestRecoveryCompletesStepWhoseSessionEnded(t *testing.T) {
	db := getWorkflowEngineTestDB(t)
	defer db.Close()
	ctx := context.Background()

	old := time.Now().UTC().Add(-72 * time.Hour)
	sessionID := uuid.New().String()
	// One step only: completing it dispatches nothing, and the engine in
	// this test has no dispatcher to dispatch with.
	run := insertRecoveryFixture(t, db, []WorkflowStep{{ID: "implement", Agent: "dev"}},
		"running", &old, nil, &old, &sessionID)

	if _, err := db.Exec(ctx, `
		INSERT INTO sessions (id, task_id, team_id, submitter, prompt, provider, started_at, finished_at, outcome)
		VALUES ($1, $2, $3, 'recovery-test', 'recovery test session', 'test', $4, $4, 'completed')
	`, sessionID, uuid.New().String(), run.TeamID, old); err != nil {
		t.Fatalf("creating session: %v", err)
	}

	we := &WorkflowEngine{db: db}
	if err := we.resumeWorkflowRun(ctx, run); err != nil {
		t.Fatalf("resumeWorkflowRun with an ended session: %v", err)
	}

	var stepStatus string
	if err := db.QueryRow(ctx, `
		SELECT status FROM workflow_run_steps WHERE run_id = $1 AND step_id = 'implement'
	`, run.ID).Scan(&stepStatus); err != nil {
		t.Fatalf("reading step status back: %v", err)
	}
	if stepStatus != "completed" {
		t.Fatalf("step status after recovery = %q, want completed", stepStatus)
	}
}

// TestRecoveryResumesRecentRun: a run with fresh activity is not stale and
// resumes as before, including tolerating steps with no rows.
func TestRecoveryResumesRecentRun(t *testing.T) {
	db := getWorkflowEngineTestDB(t)
	defer db.Close()

	now := time.Now().UTC()
	run := insertRecoveryFixture(t, db, recoverySteps(), "running", &now, nil, &now, nil)

	we := &WorkflowEngine{db: db}
	if !we.recoverRun(context.Background(), run) {
		t.Fatal("recoverRun did not resume a recent run")
	}
	if got := runStatus(t, db, run.ID); got != "running" {
		t.Fatalf("recent run status after recovery = %q, want running", got)
	}
	var rows int
	if err := db.QueryRow(context.Background(), `SELECT COUNT(*) FROM workflow_run_steps WHERE run_id = $1`, run.ID).Scan(&rows); err != nil {
		t.Fatalf("counting step rows: %v", err)
	}
	if rows != 1 {
		t.Fatalf("recovery created step rows: %d, want 1", rows)
	}
}
