package engine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/event"
	"github.com/alexou8/relab/internal/store"
)

// Every transaction that changes a run takes its locks in one order: the worker
// it acts for, then the run, then the tasks. Whoever has the run may take any
// task of it, and nobody waits for a run while holding a task, so a cancellation
// cannot meet a completion, a claim or a sweep coming the other way. A
// transaction that needs several runs takes them in the order of their ids, or
// without waiting. patience.go says how long anyone waits.
//
// The time is read only once the locks are held, and is the database's. A lease
// is a promise about time made between processes that need not agree on it, and
// a transaction that was made to wait has to be judged by when it got through:
// a time from before the wait brings an expired attempt back to life.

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

// guard is what a transaction that acts for an attempt begins with. It takes the
// locks that keep its answer true until the transaction ends, and returns the
// time by which it was given. An error that is ErrLeaseLost says that the
// attempt has no say any more.
type guard func(ctx context.Context, tx store.Conn) (time.Time, error)

type guardKey struct{}

// withGuard has whatever records a fault on this context ask the guard first.
// The fault source is reached through an interface that knows nothing of leases,
// and cancelling the context would not do: some faults strike on one that has
// been detached from the task's time.
func withGuard(ctx context.Context, may guard) context.Context {
	return context.WithValue(ctx, guardKey{}, may)
}

// RecordFault writes a fault into its run's journal, and commits it, before the
// fault takes effect. An error means the fault is not to take effect: an attempt
// that has lost its lease, or whose run is over, is not struck any more, because
// nothing in the run would show it and a crash would hit work that is somebody
// else's by now.
func (e *Engine) RecordFault(ctx context.Context, runID uuid.UUID, taskName string, payload event.FaultInjectedPayload) error {
	may, ok := ctx.Value(guardKey{}).(guard)
	if !ok {
		may = func(ctx context.Context, tx store.Conn) (time.Time, error) {
			if err := holdOpenRun(ctx, tx, runID); err != nil {
				return time.Time{}, err
			}
			return e.timeIn(ctx, tx)
		}
	}
	err := e.inTx(ctx, func(ctx context.Context, tx store.Conn) error {
		now, err := may(ctx, tx)
		if err != nil {
			return err
		}
		_, err = event.Append(ctx, tx, runID, payload, event.Meta{TaskName: taskName, OccurredAt: now})
		return err
	})
	if err != nil {
		return fmt.Errorf("engine: record %s in run %s: %w", payload.FaultType, runID, err)
	}
	return nil
}

// held is the guard for everything an attempt does until its outcome is
// recorded: starting, renewing, finishing, beginning an effect, being struck by
// a fault. The attempt has to be the worker's own, its lease neither run out nor
// revoked, the run open, and the worker not written off.
//
// Two writes go without it, and must: the ledger's record of an effect, and the
// outcome of its measurement. By then the effect has happened. Refusing to say
// so would not undo it, only leave the next attempt to perform it again. Each is
// written under a key that no other attempt overwrites. What the fence does
// instead is refuse the beginning of an effect, which is the last moment at which
// it can be prevented.
func (e *Engine) held(lease Lease, workerID uuid.UUID) guard {
	return func(ctx context.Context, tx store.Conn) (time.Time, error) {
		if err := holdWorker(ctx, tx, workerID); err != nil {
			if errors.Is(err, ErrWorkerLost) {
				err = fmt.Errorf("%w: %w", ErrLeaseLost, err)
			}
			return time.Time{}, err
		}
		var runID uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT run_id FROM tasks WHERE id = $1`, lease.TaskID).Scan(&runID); err != nil {
			return time.Time{}, fmt.Errorf("read task %s: %w", lease.TaskID, store.Classify(err))
		}
		if err := holdOpenRun(ctx, tx, runID); err != nil {
			return time.Time{}, err
		}
		var (
			attempt int
			holder  *uuid.UUID
			expires *time.Time
		)
		if err := tx.QueryRow(ctx, `
			SELECT attempt, worker_id, lease_expires_at FROM tasks WHERE id = $1 FOR UPDATE`,
			lease.TaskID).Scan(&attempt, &holder, &expires); err != nil {
			return time.Time{}, fmt.Errorf("lock task %s: %w", lease.TaskID, store.Classify(err))
		}
		now, err := e.timeIn(ctx, tx)
		if err != nil {
			return time.Time{}, err
		}
		// Only LEASED and RUNNING tasks have a lease, which the schema enforces.
		if attempt != lease.Attempt || holder == nil || *holder != workerID ||
			expires == nil || !expires.After(now) {
			return time.Time{}, ErrLeaseLost
		}
		return now, nil
	}
}

// delivered is the guard for what an attempt still does once its outcome is
// recorded, which is to have the task delivered to it again. There is no lease
// left to hold. The run still has to be open and the worker not written off.
func (e *Engine) delivered(runID, workerID uuid.UUID) guard {
	return func(ctx context.Context, tx store.Conn) (time.Time, error) {
		if err := holdWorker(ctx, tx, workerID); err != nil {
			if errors.Is(err, ErrWorkerLost) {
				err = fmt.Errorf("%w: %w", ErrLeaseLost, err)
			}
			return time.Time{}, err
		}
		if err := holdOpenRun(ctx, tx, runID); err != nil {
			return time.Time{}, err
		}
		return e.timeIn(ctx, tx)
	}
}

// lockRun takes a run and returns its status. It does not conflict with rows
// being inserted that refer to the run.
func lockRun(ctx context.Context, tx store.Conn, runID uuid.UUID) (RunStatus, error) {
	var status RunStatus
	if err := tx.QueryRow(ctx,
		`SELECT status FROM runs WHERE id = $1 FOR NO KEY UPDATE`, runID).Scan(&status); err != nil {
		return "", fmt.Errorf("lock run %s: %w", runID, store.Classify(err))
	}
	return status, nil
}

func holdOpenRun(ctx context.Context, tx store.Conn, runID uuid.UUID) error {
	status, err := lockRun(ctx, tx, runID)
	if err == nil && status.Terminal() {
		err = fmt.Errorf("%w: the run is %s", ErrLeaseLost, status)
	}
	return err
}

// timeIn returns the time now by the database's clock. Everything a lease or a
// heartbeat is dated by, and everything that is compared with one, comes from
// here. It is a statement of its own because PostgreSQL works out the columns of
// a locking query before it waits for the lock.
func (e *Engine) timeIn(ctx context.Context, conn store.Conn) (time.Time, error) {
	if e.clock != nil {
		return e.clock().UTC(), nil
	}
	var now time.Time
	if err := conn.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return time.Time{}, fmt.Errorf("read the database's clock: %w", store.Classify(err))
	}
	return now.UTC(), nil
}

// Now returns the time by the clock a run's history is dated with, for a caller
// that wants to compare the two.
func (e *Engine) Now(ctx context.Context) (time.Time, error) {
	now, err := e.timeIn(ctx, e.db.Conn())
	if err != nil {
		return time.Time{}, fmt.Errorf("engine: %w", err)
	}
	return now, nil
}

// RenewLease extends the leases a worker holds. It returns the ones it extended
// and the ones that are gone: executing work that has been given to someone else
// burns capacity on a result that will be discarded.
//
// A lease in neither list could not be decided, because its run was busy or, if
// there is an error, because of that. It may be perfectly good. A busy run is
// come back to until it is time to renew the others again.
//
// It returns ErrWorkerLost if the worker has been written off, whose leases were
// released for others to take.
func (e *Engine) RenewLease(ctx context.Context, workerID uuid.UUID, leases []Lease) (renewed, lost []Lease, err error) {
	writtenOff := false
	// One transaction each, so that a worker with tasks in many runs never holds
	// one run while waiting for another.
	_, err = eachInTurn(ctx, leases, e.timing.LeaseRenewInterval, func(lease Lease, wait time.Duration) error {
		if writtenOff {
			return nil
		}
		err := e.db.InTxWaiting(ctx, wait, func(ctx context.Context, tx store.Conn) error {
			now, err := e.held(lease, workerID)(ctx, tx)
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `UPDATE tasks SET lease_expires_at = $2, updated_at = $3 WHERE id = $1`,
				lease.TaskID, now.Add(e.timing.LeaseDuration), now)
			return err
		})
		switch {
		case err == nil:
			renewed = append(renewed, lease)
		case errors.Is(err, ErrWorkerLost):
			writtenOff = true
		case errors.Is(err, ErrLeaseLost):
			lost = append(lost, lease)
			return nil
		}
		return err
	})
	if err != nil {
		err = fmt.Errorf("engine: renew leases for worker %s: %w", workerID, err)
	}
	return renewed, lost, err
}
