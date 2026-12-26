package engine

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/store"
)

// WorkerStatus is a worker's liveness as the coordinator sees it.
type WorkerStatus string

// The worker states. SUSPECT exists so that a single missed heartbeat never
// costs a worker its tasks: a GC pause or a scheduling hiccup is common, and
// reclaiming work from a healthy worker turns a hiccup into duplicate
// execution.
const (
	WorkerHealthy WorkerStatus = "HEALTHY"
	WorkerSuspect WorkerStatus = "SUSPECT"
	WorkerLost    WorkerStatus = "LOST"
	// WorkerStopped is a worker that said it was leaving. It is reported
	// separately from LOST because an operator reading the worker table wants
	// to know whether a worker's absence was expected, and a redeploy that
	// looks identical to a crash makes a real crash easy to miss.
	WorkerStopped WorkerStatus = "STOPPED"
)

// Worker is a registered execution process.
type Worker struct {
	ID            uuid.UUID
	Hostname      string
	Version       string
	Status        WorkerStatus
	Capacity      int
	ActiveTasks   int
	LastHeartbeat time.Time
	RegisteredAt  time.Time
	// RunID is the one run this worker executes, or nil for an ordinary worker.
	RunID *uuid.UUID
}

// WorkerRegistration is what a process announces about itself.
type WorkerRegistration struct {
	Hostname string
	Version  string
	Capacity int
	// RunID binds the worker to one run. It can then claim from no other, and
	// is the only kind of worker that can claim from an exclusive run.
	RunID *uuid.UUID
}

// RegisterWorker records a worker and returns its id.
func (e *Engine) RegisterWorker(ctx context.Context, reg WorkerRegistration) (uuid.UUID, error) {
	if reg.Capacity <= 0 {
		reg.Capacity = 1
	}
	id := uuid.New()
	now, err := e.Now(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	_, err = e.db.Conn().Exec(ctx, `
		INSERT INTO workers (id, hostname, version, status, capacity, active_tasks, last_heartbeat, registered_at, run_id)
		VALUES ($1, $2, $3, 'HEALTHY', $4, 0, $5, $5, $6)`,
		id, reg.Hostname, reg.Version, reg.Capacity, now, reg.RunID)
	if err != nil {
		return uuid.Nil, fmt.Errorf("engine: register worker on %s: %w", reg.Hostname, store.Classify(err))
	}
	return id, nil
}

// Heartbeat records liveness and the worker's current load.
//
// A heartbeat from a worker the coordinator has already declared LOST does not
// resurrect it. The worker's leases have been handed to others, and letting it
// return to HEALTHY would leave two workers believing they own the same tasks.
// The worker sees the refusal and re-registers under a new id.
func (e *Engine) Heartbeat(ctx context.Context, workerID uuid.UUID, activeTasks int) error {
	now, err := e.Now(ctx)
	if err != nil {
		return err
	}
	tag, err := e.db.Conn().Exec(ctx, `
		UPDATE workers
		SET last_heartbeat = $1, active_tasks = $2, status = 'HEALTHY'
		WHERE id = $3 AND status NOT IN ('LOST', 'STOPPED')`, now, activeTasks, workerID)
	if err != nil {
		return fmt.Errorf("engine: heartbeat for worker %s: %w", workerID, store.Classify(err))
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("engine: heartbeat for worker %s: %w", workerID, ErrWorkerLost)
	}
	return nil
}

// ErrWorkerLost reports that the coordinator has already declared this worker
// dead and released its leases.
var ErrWorkerLost = fmt.Errorf("worker has been declared lost and its leases released")

// holdWorker refuses a worker that has been declared LOST or has STOPPED, and
// keeps a live one from becoming either until the transaction ends.
//
// The lock is what makes the check mean something. A sweep that has written the
// worker off and not yet committed would otherwise be invisible, and a renewal
// arriving then would undo the release of its leases.
//
// It is the weakest lock there is, which writeOff conflicts with and an ordinary
// update does not. The holder may go on to wait for a run, and the worker has to
// be able to report itself meanwhile, or it would be written off for waiting.
func holdWorker(ctx context.Context, tx store.Conn, workerID uuid.UUID) error {
	var status WorkerStatus
	if err := tx.QueryRow(ctx, `SELECT status FROM workers WHERE id = $1 FOR KEY SHARE`,
		workerID).Scan(&status); err != nil {
		return fmt.Errorf("read worker %s: %w", workerID, store.Classify(err))
	}
	if status != WorkerHealthy && status != WorkerSuspect {
		return ErrWorkerLost
	}
	return nil
}

// writeOff ends a worker and reports whether there was one to end. If since is
// given, a worker heard of later than that is left alone. It waits for whatever
// the worker is in the middle of, see holdWorker, which an UPDATE by itself would
// not.
func writeOff(ctx context.Context, tx store.Conn, workerID uuid.UUID, as WorkerStatus, since *time.Time) (bool, error) {
	if _, err := tx.Exec(ctx, `SELECT 1 FROM workers WHERE id = $1 FOR UPDATE`, workerID); err != nil {
		return false, fmt.Errorf("lock worker %s: %w", workerID, store.Classify(err))
	}
	tag, err := tx.Exec(ctx, `
		UPDATE workers SET status = $2
		WHERE id = $1 AND status IN ('HEALTHY', 'SUSPECT') AND ($3::timestamptz IS NULL OR last_heartbeat <= $3)`, workerID, as, since)
	if err != nil {
		return false, fmt.Errorf("mark worker %s %s: %w", workerID, as, store.Classify(err))
	}
	return tag.RowsAffected() > 0, nil
}

// ListWorkers returns the registered workers, most recently seen first.
func (e *Engine) ListWorkers(ctx context.Context) ([]Worker, error) {
	rows, err := e.db.Conn().Query(ctx, `
		SELECT id, hostname, version, status, capacity, active_tasks, last_heartbeat, registered_at, run_id
		FROM workers ORDER BY last_heartbeat DESC`)
	if err != nil {
		return nil, fmt.Errorf("engine: list workers: %w", store.Classify(err))
	}
	defer rows.Close()

	var workers []Worker
	for rows.Next() {
		var w Worker
		if err := rows.Scan(&w.ID, &w.Hostname, &w.Version, &w.Status, &w.Capacity,
			&w.ActiveTasks, &w.LastHeartbeat, &w.RegisteredAt, &w.RunID); err != nil {
			return nil, fmt.Errorf("engine: scan worker: %w", store.Classify(err))
		}
		workers = append(workers, w)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("engine: list workers: %w", store.Classify(err))
	}
	return workers, nil
}

// RetireWorker records that a worker is shutting down deliberately.
//
// A worker that exits without saying so is discovered by the reaper five missed
// heartbeats later and declared LOST, and that path still has to work — it is
// the only one available to a process that loses power. Retiring is not a
// replacement for it, only a way for a process that does get to speak to say
// which of the two happened.
//
// Any lease the worker still holds is released, because a worker that has said
// it is leaving will not renew. That is announced to each affected run as
// WORKER_LOST: from the run's point of view the holder of its task did go away,
// and the journal describes what happened to the run rather than how the
// process felt about it. A worker that finished its work before exiting — the
// ordinary case — holds nothing and writes no events at all.
func (e *Engine) RetireWorker(ctx context.Context, workerID uuid.UUID) error {
	err := e.inTx(ctx, func(ctx context.Context, tx store.Conn) error {
		stopped, err := writeOff(ctx, tx, workerID, WorkerStopped, nil)
		if err != nil || !stopped {
			// Already LOST or already STOPPED. Either way there is nothing to
			// retire, and nothing to release that the reaper has not released.
			return err
		}
		return e.dispossess(ctx, tx, workerID)
	})
	if err != nil {
		return fmt.Errorf("engine: retire worker %s: %w", workerID, store.Classify(err))
	}
	return nil
}

// CloseRunWorkers marks the workers bound to a run LOST if they never said they
// were leaving.
//
// It is for whoever started them, once every process has ended. A worker killed
// late in an experiment is otherwise left HEALTHY for good: the run it was for
// is over, so nothing is sweeping on its behalf any more.
func (e *Engine) CloseRunWorkers(ctx context.Context, runID uuid.UUID) error {
	if _, err := e.db.Conn().Exec(ctx, `
		UPDATE workers SET status = 'LOST'
		WHERE id IN (
			SELECT id FROM workers WHERE run_id = $1 AND status IN ('HEALTHY', 'SUSPECT') FOR UPDATE
		)`, runID); err != nil {
		return fmt.Errorf("engine: close the workers of run %s: %w", runID, store.Classify(err))
	}
	return nil
}
