package engine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/store"
)

// Lease names one worker's hold on a task: the attempt it claimed. A task alone
// does not say it, because the same worker may come to hold a later attempt
// while something of the earlier one is still going on.
type Lease struct {
	TaskID  uuid.UUID
	Attempt int
}

// Lease returns the hold the claim gave.
func (t ClaimedTask) Lease() Lease { return leaseOf(t.Task) }

func leaseOf(t Task) Lease { return Lease{TaskID: t.ID, Attempt: t.Attempt} }

// heldCondition is the one condition under which a worker may change anything
// on behalf of an attempt: the attempt is its own, the lease has neither run out
// nor been revoked, the run is open, and nobody has written the worker off. Its
// parameters are those of heldArgs.
//
// It is part of the statement that makes the change, never a check before it.
// The worker's row is locked, so a sweep that has written it off and not yet
// committed is waited for rather than missed, and one that comes later waits
// for this transaction. Shared, because a worker renews one lease while it
// completes under another.
//
// The worker's status and the run's are there as well as the deadline because
// revoking a lease moves the deadline to the revoker's now, which a worker whose
// clock is behind would take to be in the future.
const heldCondition = `
	tasks.id = $1 AND tasks.attempt = $2 AND tasks.worker_id = $3
	AND tasks.status IN ('LEASED', 'RUNNING') AND tasks.lease_expires_at > $4
	AND EXISTS (SELECT 1 FROM runs WHERE runs.id = tasks.run_id AND runs.completed_at IS NULL)
	AND EXISTS (
		SELECT 1 FROM workers
		WHERE workers.id = $3 AND workers.status IN ('HEALTHY', 'SUSPECT')
		FOR SHARE)`

func heldArgs(lease Lease, workerID uuid.UUID, now time.Time, more ...any) []any {
	return append([]any{lease.TaskID, lease.Attempt, workerID, now}, more...)
}

// updateHeld changes a task on behalf of the worker holding it, and returns
// ErrLeaseLost if it does not. sql is an UPDATE of tasks ending in
// heldCondition; parameters of its own start at $5.
func updateHeld(ctx context.Context, tx store.Conn, sql string, args []any) error {
	tag, err := tx.Exec(ctx, sql, args...)
	if err != nil {
		return store.Classify(err)
	}
	if tag.RowsAffected() == 0 {
		return ErrLeaseLost
	}
	return nil
}

// requireHeld is the fence for a change that is not to the task itself. The
// task stays the worker's until the transaction ends.
func requireHeld(ctx context.Context, tx store.Conn, lease Lease, workerID uuid.UUID, now time.Time) error {
	var held int
	err := tx.QueryRow(ctx, `SELECT 1 FROM tasks WHERE `+heldCondition+` FOR SHARE`,
		heldArgs(lease, workerID, now)...).Scan(&held)
	if errors.Is(store.Classify(err), store.ErrNotFound) {
		return ErrLeaseLost
	}
	if err != nil {
		return fmt.Errorf("check the lease: %w", store.Classify(err))
	}
	return nil
}

// RenewLease extends the leases a worker holds, and returns the ones it
// extended. The caller needs to know which are gone: executing work that has
// been given to someone else burns capacity on a result that will be discarded.
//
// It returns ErrWorkerLost if the worker has been written off, whose leases were
// released for others to take.
func (e *Engine) RenewLease(ctx context.Context, workerID uuid.UUID, leases []Lease) ([]Lease, error) {
	renewed := make([]Lease, 0, len(leases))
	for _, lease := range leases {
		now := e.now()
		// One statement each, so that a worker with many tasks never holds the
		// lock of one while waiting for another's.
		err := updateHeld(ctx, e.db.Conn(), `
			UPDATE tasks SET lease_expires_at = $5, updated_at = $4 WHERE `+heldCondition,
			heldArgs(lease, workerID, now, now.Add(e.timing.LeaseDuration)))
		switch {
		case err == nil:
			renewed = append(renewed, lease)
		case !errors.Is(err, ErrLeaseLost):
			return nil, fmt.Errorf("engine: renew leases for worker %s: %w", workerID, err)
		}
	}
	if len(renewed) < len(leases) {
		// Only to say why. Nothing is changed on the strength of it.
		if err := holdWorker(ctx, e.db.Conn(), workerID); err != nil {
			return nil, fmt.Errorf("engine: renew leases for worker %s: %w", workerID, err)
		}
	}
	return renewed, nil
}
