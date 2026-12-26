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

// ReapResult counts what one sweep did.
type ReapResult struct {
	LeasesExpired   int
	TasksRequeued   int
	TasksDead       int
	WorkersSuspect  int
	WorkersLost     int
	RetriesPromoted int
}

// Empty reports whether the sweep found nothing to do, which is the normal
// case and is worth not logging.
func (r ReapResult) Empty() bool {
	return r == ReapResult{}
}

// Reap performs one recovery sweep: expire leases, requeue or dead-letter the
// tasks they held, move silent workers towards LOST, and promote due retries.
//
// This is the only thing that turns a crashed worker back into progress. It is
// deliberately a sweep over database state rather than a reaction to an event:
// a worker that is gone sends no notification, and a coordinator that restarts
// must recover the same way whether it was running when the worker died or
// started afterwards.
//
// The order matters. Leases are expired first, so that a task held by a worker
// that is about to be declared LOST is already back in the queue by the time
// the worker row changes; doing it the other way round leaves a window in which
// the worker is LOST and its tasks are still marked as held by it.
func (e *Engine) Reap(ctx context.Context) (ReapResult, error) {
	return e.reap(ctx, nil)
}

// ReapRun is Reap for one run and the workers bound to it.
//
// An experiment compresses the recovery windows so that it finishes in seconds.
// Applied to the whole database, a two-second idea of "silent" declares every
// ordinary worker lost and hands its tasks to somebody else.
func (e *Engine) ReapRun(ctx context.Context, runID uuid.UUID) (ReapResult, error) {
	return e.reap(ctx, &runID)
}

func (e *Engine) reap(ctx context.Context, runID *uuid.UUID) (ReapResult, error) {
	// One part failing says nothing about the others, and one bad run must not
	// keep the rest from being recovered.
	var result ReapResult
	var expiry, silence, retries error
	result.LeasesExpired, result.TasksRequeued, result.TasksDead, expiry = e.expireLeases(ctx, runID)
	result.WorkersSuspect, result.WorkersLost, silence = e.sweepWorkers(ctx, runID)
	result.RetriesPromoted, retries = e.promoteDueRetries(ctx, runID, 200)
	return result, errors.Join(expiry, silence, retries)
}

// expireLeases hands back every task whose lease has run out.
//
// A task is requeued if it has attempts left and dead-lettered if it does not.
// The attempt was already consumed at claim time, so a worker that dies while
// holding a task does not get to retry it indefinitely.
//
// Each run is a transaction of its own. Two sweeps at once meet at a run, and
// the second finds nothing left to do there.
func (e *Engine) expireLeases(ctx context.Context, runID *uuid.UUID) (expired, requeued, dead int, err error) {
	runs, err := e.runsWith(ctx,
		`status IN ('LEASED', 'RUNNING') AND lease_expires_at <= $1`, runID, sweepLimit)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("engine: expire leases: %w", err)
	}
	err = e.recoverRuns(ctx, runs, func(ctx context.Context, tx store.Conn, run uuid.UUID) (func(), error) {
		again, over, err := e.expireLeasesIn(ctx, tx, run)
		return func() { expired, requeued, dead = expired+again+over, requeued+again, dead+over }, err
	})
	if err != nil {
		return expired, requeued, dead, fmt.Errorf("engine: expire leases: %w", err)
	}
	return expired, requeued, dead, nil
}

// sweepLimit bounds how many runs one sweep looks for. The next one, a moment
// later, finds the rest. It does not count tasks: a run with enough of them,
// that is busy each time, would keep the sweep from ever getting to another.
const sweepLimit = 200

// runsWith returns the runs that have tasks meeting a condition at the time $1,
// those waiting longest first. Nothing is locked: it says where to look, and
// whoever looks there asks again.
func (e *Engine) runsWith(ctx context.Context, condition string, runID *uuid.UUID, limit int) ([]uuid.UUID, error) {
	now, err := e.timeIn(ctx, e.db.Conn())
	if err != nil {
		return nil, err
	}
	return store.Column[uuid.UUID](e.db.Conn().Query(ctx, `
		SELECT run_id FROM tasks
		WHERE `+condition+` AND ($2::uuid IS NULL OR run_id = $2)
		GROUP BY run_id
		ORDER BY min(coalesce(lease_expires_at, scheduled_at))
		LIMIT $3`, now, runID, limit))
}

func (e *Engine) expireLeasesIn(ctx context.Context, tx store.Conn, runID uuid.UUID) (requeued, dead int, err error) {
	status, err := lockRun(ctx, tx, runID)
	if err != nil {
		return 0, 0, err
	}
	now, err := e.timeIn(ctx, tx)
	if err != nil {
		return 0, 0, err
	}
	rows, err := tx.Query(ctx, `
		SELECT `+taskColumns+`
		FROM tasks
		WHERE run_id = $2 AND status IN ('LEASED', 'RUNNING') AND lease_expires_at <= $1
		ORDER BY lease_expires_at
		FOR UPDATE`, now, runID)
	if err != nil {
		return 0, 0, fmt.Errorf("select expired leases: %w", err)
	}
	defer rows.Close()
	tasks, err := collectTasks(rows)
	if err != nil || len(tasks) == 0 {
		return 0, 0, err
	}
	// A cancelled or completed run's history is closed — the journal refuses
	// appends to it — so its leftover tasks are released quietly rather than
	// narrated. Requeueing them would also restart work an operator asked to
	// stop.
	if status.Terminal() {
		for _, task := range tasks {
			if err := e.releaseAbandoned(ctx, tx, task, now); err != nil {
				return 0, 0, err
			}
		}
		return 0, len(tasks), nil
	}

	def, err := definitionForRun(ctx, tx, runID)
	if err != nil {
		return 0, 0, err
	}
	for _, task := range tasks {
		if err := e.recordLeaseExpiry(ctx, tx, task, now); err != nil {
			return 0, 0, err
		}
		if task.Attempt < retryPolicyFor(def, task.Name).MaxAttempts {
			if err := e.requeue(ctx, tx, task, now); err != nil {
				return 0, 0, err
			}
			requeued++
			continue
		}
		if err := e.deadLetterExpired(ctx, tx, task, now); err != nil {
			return 0, 0, err
		}
		if err := e.abandonDependents(ctx, tx, runID, task.Name, def, now); err != nil {
			return 0, 0, err
		}
		if err := e.settleRun(ctx, tx, runID); err != nil {
			return 0, 0, err
		}
		dead++
	}
	return requeued, dead, nil
}

func (e *Engine) recordLeaseExpiry(ctx context.Context, tx store.Conn, task Task, now time.Time) error {
	expiredAt := now
	if task.LeaseExpiresAt != nil {
		expiredAt = *task.LeaseExpiresAt
	}
	_, err := event.Append(ctx, tx, task.RunID, event.TaskLeaseExpiredPayload{
		Attempt:        task.Attempt,
		LeaseExpiredAt: expiredAt,
	}, event.Meta{TaskName: task.Name, WorkerID: task.WorkerID, OccurredAt: now})
	return err
}

// requeue returns an expired task to READY so another worker can claim it.
//
// The row is cleared of its lease and its worker, and the status guard on
// worker_id and attempt means a worker that comes back to life and completes
// the task a moment later finds its own UPDATE affecting no rows: it gets
// ErrLeaseLost and discards its result, rather than overwriting the attempt
// that has already been handed to someone else.
func (e *Engine) requeue(ctx context.Context, tx store.Conn, task Task, now time.Time) error {
	if err := task.Status.Transition(TaskReady); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `
		UPDATE tasks
		SET status = 'READY', worker_id = NULL, lease_expires_at = NULL,
		    scheduled_at = $1, updated_at = $1, started_at = NULL
		WHERE id = $2 AND status IN ('LEASED', 'RUNNING') AND attempt = $3`,
		now, task.ID, task.Attempt)
	if err != nil {
		return fmt.Errorf("requeue task %s: %w", task.Name, err)
	}
	if tag.RowsAffected() == 0 {
		// The worker completed the task between the select and the update.
		// That is a legitimate outcome, not an error: the work is done.
		return nil
	}
	_, err = event.Append(ctx, tx, task.RunID, event.TaskRequeuedPayload{
		Attempt:     task.Attempt,
		NextAttempt: task.Attempt + 1,
		Reason:      "lease expired",
	}, event.Meta{TaskName: task.Name, OccurredAt: now})
	return err
}

func (e *Engine) deadLetterExpired(ctx context.Context, tx store.Conn, task Task, now time.Time) error {
	if _, err := tx.Exec(ctx, `
		UPDATE tasks
		SET status = 'DEAD', worker_id = NULL, lease_expires_at = NULL,
		    completed_at = $1, updated_at = $1,
		    error = coalesce(error, 'lease expired with no attempts remaining')
		WHERE id = $2 AND status IN ('LEASED', 'RUNNING') AND attempt = $3`,
		now, task.ID, task.Attempt); err != nil {
		return fmt.Errorf("dead-letter expired task %s: %w", task.Name, err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO dead_letters (task_id, run_id, reason, attempts, last_worker, created_at)
		VALUES ($1, $2, 'lease expired with no attempts remaining', $3, $4, $5)
		ON CONFLICT (task_id) DO NOTHING`,
		task.ID, task.RunID, max(task.Attempt, 1), task.WorkerID, now); err != nil {
		return fmt.Errorf("record dead letter for %s: %w", task.Name, err)
	}
	_, err := event.Append(ctx, tx, task.RunID, event.TaskDeadLetteredPayload{
		Attempts: task.Attempt,
		Reason:   "lease expired with no attempts remaining",
	}, event.Meta{TaskName: task.Name, OccurredAt: now})
	return err
}

// sweepWorkers moves workers along HEALTHY -> SUSPECT -> LOST by heartbeat age,
// and releases the leases of the ones it declares lost.
//
// Two thresholds rather than one: a single missed heartbeat is a GC pause or a
// scheduling hiccup, and reclaiming work from a worker that is merely busy
// turns a hiccup into duplicate execution. SUSPECT is visible in `relab
// workers` without costing the worker anything.
//
// Each lost worker is a transaction of its own, in which it is asked again
// whether the worker is silent. A worker's row is not waited for: whoever has it
// is either the worker reporting itself or another sweep.
func (e *Engine) sweepWorkers(ctx context.Context, runID *uuid.UUID) (suspect, lost int, err error) {
	now, err := e.Now(ctx)
	if err != nil {
		return 0, 0, err
	}
	beat := e.timing.HeartbeatInterval
	suspectAfter := now.Add(-beat * time.Duration(e.timing.SuspectAfterBeats))
	lostAfter := now.Add(-beat * time.Duration(e.timing.LostAfterBeats))

	conn := e.db.Conn()
	tag, err := conn.Exec(ctx, `
		UPDATE workers SET status = 'SUSPECT'
		WHERE id IN (
			SELECT id FROM workers
			WHERE status = 'HEALTHY' AND last_heartbeat <= $1 AND ($2::uuid IS NULL OR run_id = $2)
			FOR NO KEY UPDATE SKIP LOCKED
		)`, suspectAfter, runID)
	if err != nil {
		return 0, 0, fmt.Errorf("engine: mark workers suspect: %w", store.Classify(err))
	}
	suspect = int(tag.RowsAffected())

	silent, err := store.Column[uuid.UUID](conn.Query(ctx, `
		SELECT id FROM workers
		WHERE status IN ('HEALTHY', 'SUSPECT') AND last_heartbeat <= $1
		  AND ($2::uuid IS NULL OR run_id = $2)`, lostAfter, runID))
	if err != nil {
		return suspect, 0, fmt.Errorf("engine: find lost workers: %w", err)
	}
	// One that has work in a busy run stays as it is for now. Its other leases do
	// not depend on it: they run out by themselves.
	_, err = eachInTurn(ctx, silent, e.timing.LeaseDuration/10, func(id uuid.UUID, wait time.Duration) error {
		gone := false
		err := e.db.InTxWaiting(ctx, wait, func(ctx context.Context, tx store.Conn) error {
			var err error
			if gone, err = writeOff(ctx, tx, id, WorkerLost, &lostAfter); err != nil || !gone {
				return err
			}
			return e.dispossess(ctx, tx, id)
		})
		if err != nil {
			return fmt.Errorf("mark worker %s lost: %w", id, err)
		}
		if gone {
			lost++
		}
		return nil
	})
	if err != nil {
		return suspect, lost, fmt.Errorf("engine: %w", err)
	}
	return suspect, lost, nil
}

// dispossess releases every lease of a worker that has just been written off, in
// the same transaction, and tells the runs it was working for.
//
// The leases are released at once rather than left to run out. The worker is
// gone; making its tasks serve out the remainder adds latency for no benefit.
func (e *Engine) dispossess(ctx context.Context, tx store.Conn, workerID uuid.UUID) error {
	// The worker's row is locked, so it takes no more tasks. The runs are taken
	// in the order of their ids: another worker may be leaving some of the same.
	if _, err := tx.Exec(ctx, `
		SELECT 1 FROM runs
		WHERE id IN (SELECT run_id FROM tasks WHERE worker_id = $1 AND status IN ('LEASED', 'RUNNING'))
		ORDER BY id
		FOR NO KEY UPDATE`, workerID); err != nil {
		return fmt.Errorf("lock the runs of worker %s: %w", workerID, err)
	}
	now, err := e.timeIn(ctx, tx)
	if err != nil {
		return err
	}
	released, err := e.releaseLeasesOf(ctx, tx, workerID, now)
	if err != nil || released == 0 {
		return err
	}
	return e.announceWorkerLost(ctx, tx, workerID, released, now)
}

// releaseLeasesOf expires every lease held by a worker by moving the deadline
// into the past. The next expireLeases sweep — or the rest of this one on a
// later tick — requeues them through the normal path, so a released lease and
// an expired one produce exactly the same events.
func (e *Engine) releaseLeasesOf(ctx context.Context, tx store.Conn, workerID uuid.UUID, now time.Time) (int, error) {
	tag, err := tx.Exec(ctx, `
		UPDATE tasks SET lease_expires_at = $1, updated_at = $1
		WHERE worker_id = $2 AND status IN ('LEASED', 'RUNNING')`, now, workerID)
	if err != nil {
		return 0, fmt.Errorf("release leases of worker %s: %w", workerID, err)
	}
	return int(tag.RowsAffected()), nil
}

// announceWorkerLost records WORKER_LOST against each run the worker was
// holding work for. Worker liveness is process-scoped, but a run's journal has
// to be able to explain why its task was taken away, so the event is written
// where the explanation is needed.
func (e *Engine) announceWorkerLost(ctx context.Context, tx store.Conn, workerID uuid.UUID,
	released int, now time.Time) error {
	// Only runs that are still open and that the worker was actually holding
	// work for. A finished run's history is finished — appending to it is
	// refused — and a worker's death is not part of the story of a run that had
	// already completed.
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT t.run_id
		FROM tasks t JOIN runs r ON r.id = t.run_id
		WHERE t.worker_id = $1
		  AND t.status IN ('LEASED', 'RUNNING')
		  AND r.completed_at IS NULL`, workerID)
	if err != nil {
		return fmt.Errorf("find runs of lost worker %s: %w", workerID, store.Classify(err))
	}
	var runIDs []uuid.UUID
	func() {
		defer rows.Close()
		for rows.Next() {
			var id uuid.UUID
			if err = rows.Scan(&id); err != nil {
				return
			}
			runIDs = append(runIDs, id)
		}
		err = rows.Err()
	}()
	if err != nil {
		return fmt.Errorf("find runs of lost worker %s: %w", workerID, store.Classify(err))
	}

	for _, runID := range runIDs {
		if _, err := event.Append(ctx, tx, runID, event.WorkerLostPayload{
			MissedBeats:    e.timing.LostAfterBeats,
			LeasesReleased: released,
		}, event.Meta{WorkerID: &workerID, OccurredAt: now}); err != nil {
			return err
		}
	}
	return nil
}

// releaseAbandoned ends a task whose run has already closed.
//
// It writes no event. The run's terminal event is its last by construction, and
// the task did not fail — its run was cancelled or finished around it — so
// there is nothing about it that belongs in a history that is already complete.
// The row is still cleaned up, because a task left LEASED against a dead worker
// would be re-examined by every subsequent sweep.
func (e *Engine) releaseAbandoned(ctx context.Context, tx store.Conn, task Task, now time.Time) error {
	if _, err := tx.Exec(ctx, `
		UPDATE tasks
		SET status = 'DEAD', worker_id = NULL, lease_expires_at = NULL,
		    completed_at = $1, updated_at = $1,
		    error = coalesce(error, 'run was no longer active when the lease expired')
		WHERE id = $2 AND status IN ('LEASED', 'RUNNING')`,
		now, task.ID); err != nil {
		return fmt.Errorf("release abandoned task %s: %w", task.Name, err)
	}
	return nil
}
