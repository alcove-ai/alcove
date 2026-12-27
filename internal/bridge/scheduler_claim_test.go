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
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/alcove-ai/alcove/internal"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// countingDispatcher stands in for the real Dispatcher: it counts dispatches
// instead of creating sessions, so a test can assert how often a slot fired
// without NATS or a runtime.
type countingDispatcher struct {
	mu    sync.Mutex
	calls int
}

func (d *countingDispatcher) DispatchTask(ctx context.Context, req TaskRequest, submitter string, teamID ...string) (*internal.Session, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls++
	return &internal.Session{ID: uuid.New().String()}, nil
}

// failingDispatcher counts like countingDispatcher but refuses every
// dispatch, to exercise the claim's give-back path.
type failingDispatcher struct {
	countingDispatcher
}

func (d *failingDispatcher) DispatchTask(ctx context.Context, req TaskRequest, submitter string, teamID ...string) (*internal.Session, error) {
	d.mu.Lock()
	d.calls++
	d.mu.Unlock()
	return nil, errors.New("dispatch refused")
}

// newClaimTestScheduler builds a Scheduler around a fake dispatcher, with a
// poller over the same database (its query finds no event schedules, so it
// is inert here).
func newClaimTestScheduler(db *pgxpool.Pool, d taskDispatcher) *Scheduler {
	return &Scheduler{
		db:            db,
		dispatcher:    d,
		cfg:           &Config{},
		settingsStore: NewSettingsStore(db),
		poller:        &GitHubPoller{db: db, client: &http.Client{Timeout: 30 * time.Second}},
		stopCh:        make(chan struct{}),
	}
}

// createDueSchedule inserts a cron schedule whose next_run is in the past, so
// the very next tick finds it due. It returns the schedule's id.
func createDueSchedule(t *testing.T, db *pgxpool.Pool) string {
	t.Helper()
	ctx := context.Background()
	teamID := createTestTeam(t, db, "claim-test-"+uuid.New().String()[:8], false)
	schedID := uuid.New().String()
	_, err := db.Exec(ctx, `
		INSERT INTO schedules (id, name, cron, prompt, provider, scope_preset, timeout, enabled, next_run, created_at, team_id, source, trigger_type)
		VALUES ($1, 'claim-test', '* * * * *', '', '', '', 3600, true, $2, NOW(), $3, 'manual', 'cron')
	`, schedID, time.Now().UTC().Add(-time.Minute), teamID)
	require.NoError(t, err)
	return schedID
}

// TestTwoSchedulerTicksDispatchOncePerSlot reproduces a rolling replacement:
// two Bridge pods are alive at once, both tick, and both see the same due
// schedule. The claim (an atomic next_run update before dispatching) lets
// exactly one of them dispatch; before the claim, dispatch came first and
// next_run moved only afterwards, so both dispatched the slot. A third tick
// after the claim finds nothing due: the winner's next_run is in the future.
func TestTwoSchedulerTicksDispatchOncePerSlot(t *testing.T) {
	db := getWorkflowEngineTestDB(t)
	defer db.Close()
	ctx := context.Background()
	schedID := createDueSchedule(t, db)

	a := &countingDispatcher{}
	b := &countingDispatcher{}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		newClaimTestScheduler(db, a).tick(ctx)
	}()
	go func() {
		defer wg.Done()
		newClaimTestScheduler(db, b).tick(ctx)
	}()
	wg.Wait()

	total := a.calls + b.calls
	require.Equal(t, 1, total, "two concurrent ticks must dispatch the due slot exactly once (a=%d, b=%d)", a.calls, b.calls)

	var nextRun time.Time
	err := db.QueryRow(ctx, `SELECT next_run FROM schedules WHERE id = $1`, schedID).Scan(&nextRun)
	require.NoError(t, err)
	require.True(t, nextRun.After(time.Now().UTC().Add(-time.Minute)),
		"the winning tick must have advanced next_run into the future, got %v", nextRun)

	// Once the slot is claimed, a later tick dispatches nothing for it.
	c := &countingDispatcher{}
	newClaimTestScheduler(db, c).tick(ctx)
	require.Equal(t, 0, c.calls, "a tick after the slot was claimed must not dispatch it again")
}

// TestSchedulerClaimReturnsSlotOnDispatchFailure pins the give-back: a
// dispatch that fails puts next_run back where it was, so the next tick
// retries the slot — the same retry behavior the scheduler had before the
// claim — instead of silently skipping it.
func TestSchedulerClaimReturnsSlotOnDispatchFailure(t *testing.T) {
	db := getWorkflowEngineTestDB(t)
	defer db.Close()
	ctx := context.Background()
	schedID := createDueSchedule(t, db)

	fail := &failingDispatcher{}
	newClaimTestScheduler(db, fail).tick(ctx)
	require.Equal(t, 1, fail.calls, "the failing dispatch must have been attempted once")

	var nextRun time.Time
	err := db.QueryRow(ctx, `SELECT next_run FROM schedules WHERE id = $1`, schedID).Scan(&nextRun)
	require.NoError(t, err)
	require.True(t, !nextRun.After(time.Now().UTC()),
		"a failed dispatch must give the slot back for retry, got next_run %v", nextRun)

	ok := &countingDispatcher{}
	newClaimTestScheduler(db, ok).tick(ctx)
	require.Equal(t, 1, ok.calls, "the returned slot must be retried and dispatch once")
}
