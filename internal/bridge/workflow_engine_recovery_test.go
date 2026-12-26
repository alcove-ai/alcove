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
		INSERT INTO workflows (id, name, team_id, source_key, parsed, definition, owner, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $5, 'recovery-test', NOW(), NOW())
		ON CONFLICT (id) DO NOTHING
	`, workflowID, workflow.Name, teamID, "recovery/"+workflowID, parsed); err != nil {
		t.Fatalf("creating workflow: %v", err)
	}
	if _, err := db.Exec(ctx, `
		INSERT INTO workflow_runs (id, workflow_id, status, trigger_type, trigger_ref, current_step, step_outputs, team_id, owner, created_at)
		VALUES ($1, $2, 'running', 'manual', 'recovery-test', 'implement', '{}', $3, 'recovery-test', NOW())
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
