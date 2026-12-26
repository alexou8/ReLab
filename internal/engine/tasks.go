package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/event"
	"github.com/alexou8/relab/internal/retry"
	"github.com/alexou8/relab/internal/store"
	"github.com/alexou8/relab/internal/workflow"
)

// ErrLeaseLost reports that a task was no longer held by the caller when it
// tried to record an outcome. It is an ordinary condition, not a failure: it
// means the reaper decided the worker was gone and handed the task to someone
// else. The worker that lost the lease discards its result.
var ErrLeaseLost = errors.New("lease lost")

// ErrConcurrentAttempt reports that another worker was already executing this
// exact attempt. It is a scheduler bug, surfaced by the primary key on
// task_attempts, and it is what the M2 acceptance test asserts never happens.
var ErrConcurrentAttempt = errors.New("this attempt is already being executed by another worker")

// ClaimTasks atomically takes up to limit runnable tasks for a worker.
//
// The claim locks runs with `SKIP LOCKED`: concurrent claimers step over the
// runs each other is claiming from, which is what lets a worker pool scale
// without a coordinator handing out work. Losing the race returns fewer tasks,
// never an error.
//
// The attempt counter is incremented here, at claim time rather than at start
// time. A worker that claims a task and then dies before entering the handler
// has still consumed an attempt, and the alternative — incrementing on start —
// lets a worker that reliably crashes between claim and start retry forever.
//
// Which tasks are runnable depends on who is asking, and the database decides:
//
//   - A worker registered for one run gets that run's tasks and no others.
//   - Any other worker never gets a task of an exclusive run, nor one of a run
//     started under a scenario it was not started with. It would execute the
//     task without the scenario's faults, and the run would record a recovery
//     that was never needed.
func (e *Engine) ClaimTasks(ctx context.Context, workerID uuid.UUID, limit int) ([]ClaimedTask, error) {
	return e.claim(ctx, workerID, claimScope{}, limit)
}

// ClaimTasksWithScenario is ClaimTasks for a worker that holds a scenario: runs
// started under exactly that scenario are open to it as well.
func (e *Engine) ClaimTasksWithScenario(ctx context.Context, workerID uuid.UUID,
	name, hash string, limit int) ([]ClaimedTask, error) {
	return e.claim(ctx, workerID, claimScope{scenario: name, scenarioHash: hash}, limit)
}

// claimScope narrows or widens a claim beyond what the worker's own
// registration allows.
type claimScope struct {
	runID                  *uuid.UUID
	scenario, scenarioHash string
}

// claimable selects the tasks a worker may take, in a query that has t for tasks,
// r for their runs and w for the worker. Its parameters are $1 the time, $2 the
// worker, and $3 to $5 the scope.
const claimable = `
	t.status = 'READY'
	AND t.scheduled_at <= $1
	AND ($3::uuid IS NULL OR t.run_id = $3)
	AND (w.run_id = t.run_id
	     OR (w.run_id IS NULL AND NOT r.exclusive
	         AND ($3 IS NOT NULL OR r.scenario_name IS NULL
	              OR (r.scenario_name = $4 AND r.scenario_hash = $5))))`

const (
	// claimWindow is how many of the oldest tasks a claim looks at first to find
	// runs that nobody is busy with.
	claimWindow = 64
	// claimTries bounds how often a claim that waited for a run, and then found
	// its tasks taken, looks again.
	claimTries = 5
)

// claim is the shared implementation. The scope is a set of parameters of one
// condition rather than a query each, so every path takes the same locks in the
// same order.
//
// When there is nothing to claim but from busy runs it waits, for at most a lease
// duration, and looks for other work each time its patience runs out.
func (e *Engine) claim(ctx context.Context, workerID uuid.UUID, scope claimScope, limit int) ([]ClaimedTask, error) {
	if limit <= 0 {
		return nil, nil
	}
	until := time.Now().Add(e.timing.LeaseDuration)
	for tries := 0; tries < claimTries; {
		var claimed []ClaimedTask
		waited := false
		err := e.db.InTxWaiting(ctx, patience, func(ctx context.Context, tx store.Conn) error {
			if err := holdWorker(ctx, tx, workerID); err != nil {
				return err
			}
			runs, waits, err := e.lockClaimableRuns(ctx, tx, workerID, scope, limit)
			if err != nil || len(runs) == 0 {
				return err
			}
			waited = waits
			claimed, err = e.claimFrom(ctx, tx, workerID, scope, runs, limit)
			return err
		})
		switch {
		case errors.Is(err, store.ErrLockTimeout) && ctx.Err() == nil:
			if !time.Now().Before(until) {
				return nil, nil
			}
		case err != nil:
			return nil, fmt.Errorf("engine: claim tasks for worker %s: %w", workerID, err)
		case waited && len(claimed) == 0:
			// Whoever was there first took what this one came for.
			tries++
		default:
			return claimed, nil
		}
	}
	return nil, nil
}

// lockClaimableRuns takes the runs a claim is going to take tasks from, those of
// the oldest tasks first.
//
// It steps over the runs somebody else is busy with, so that claimers divide the
// queue instead of forming one. The oldest tasks usually do to find a run, but
// they may all belong to busy ones, and then the whole queue is looked through:
// a run with many tasks must not stand in front of the others. Only when that
// leaves nothing either does it wait, for the run of the oldest task, and reports
// that it did.
func (e *Engine) lockClaimableRuns(ctx context.Context, tx store.Conn, workerID uuid.UUID,
	scope claimScope, limit int) (runs []uuid.UUID, waited bool, err error) {
	now, err := e.timeIn(ctx, tx)
	if err != nil {
		return nil, false, err
	}
	args := []any{now, workerID, scope.runID, scope.scenario, scope.scenarioHash}
	free := func(window *int) ([]uuid.UUID, error) { // LIMIT NULL is no limit
		runs, err := store.Column[uuid.UUID](tx.Query(ctx, `
			SELECT r.id
			FROM runs r
			JOIN (
				SELECT run_id, min(scheduled_at) AS oldest
				FROM (
					SELECT t.run_id, t.scheduled_at
					FROM tasks t
					JOIN runs r ON r.id = t.run_id
					JOIN workers w ON w.id = $2
					WHERE `+claimable+`
					ORDER BY t.scheduled_at
					LIMIT $6
				) due
				GROUP BY run_id
			) waiting ON waiting.run_id = r.id
			ORDER BY waiting.oldest
			LIMIT $7
			FOR NO KEY UPDATE OF r SKIP LOCKED`, append(args, window, limit)...))
		if err != nil {
			return nil, fmt.Errorf("find runs to claim from: %w", err)
		}
		return runs, nil
	}
	window := max(limit, claimWindow)
	if runs, err = free(&window); err != nil || len(runs) > 0 {
		return runs, false, err
	}

	var busy uuid.UUID
	err = store.Classify(tx.QueryRow(ctx, `
		SELECT t.run_id
		FROM tasks t
		JOIN runs r ON r.id = t.run_id
		JOIN workers w ON w.id = $2
		WHERE `+claimable+`
		ORDER BY t.scheduled_at
		LIMIT 1`, args...).Scan(&busy))
	if errors.Is(err, store.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("find a run to claim from: %w", err)
	}
	if runs, err = free(nil); err != nil || len(runs) > 0 {
		return runs, false, err
	}
	if _, err := lockRun(ctx, tx, busy); err != nil {
		return nil, false, err
	}
	return []uuid.UUID{busy}, true, nil
}

// claimFrom takes up to limit tasks of runs that are already locked.
func (e *Engine) claimFrom(ctx context.Context, tx store.Conn, workerID uuid.UUID,
	scope claimScope, runs []uuid.UUID, limit int) ([]ClaimedTask, error) {
	now, err := e.timeIn(ctx, tx)
	if err != nil {
		return nil, err
	}
	leaseUntil := now.Add(e.timing.LeaseDuration)
	const claimSQL = `
		WITH runnable AS (
			SELECT t.id
			FROM tasks t
			JOIN runs r ON r.id = t.run_id
			JOIN workers w ON w.id = $2
			WHERE t.run_id = ANY($6) AND ` + claimable + `
			ORDER BY t.scheduled_at
			LIMIT $7
			FOR UPDATE OF t SKIP LOCKED
		)
		UPDATE tasks t
		SET status = 'LEASED',
		    worker_id = $2,
		    lease_expires_at = $8,
		    attempt = t.attempt + 1,
		    updated_at = $1
		FROM runnable
		WHERE t.id = runnable.id
		RETURNING ` + taskColumnsQualified
	rows, err := tx.Query(ctx, claimSQL, now, workerID, scope.runID, scope.scenario, scope.scenarioHash,
		runs, limit, leaseUntil)
	if err != nil {
		return nil, fmt.Errorf("claim: %w", err)
	}
	defer rows.Close()
	tasks, err := collectTasks(rows)
	if err != nil {
		return nil, err
	}
	claimed := make([]ClaimedTask, 0, len(tasks))
	for _, task := range tasks {
		if _, err := event.Append(ctx, tx, task.RunID, event.TaskLeasedPayload{
			Attempt:        task.Attempt,
			LeaseExpiresAt: leaseUntil,
		}, event.Meta{TaskName: task.Name, WorkerID: &workerID, OccurredAt: now}); err != nil {
			return nil, err
		}
		ct, err := e.hydrate(ctx, tx, task, leaseUntil)
		if err != nil {
			return nil, err
		}
		claimed = append(claimed, ct)
	}
	return claimed, nil
}

// ClaimTasksForRun is ClaimTasks restricted to a single run. `relab run` uses
// it so that driving one workflow locally does not consume work a deployed
// worker pool is meant to handle.
func (e *Engine) ClaimTasksForRun(ctx context.Context, workerID, runID uuid.UUID, limit int) ([]ClaimedTask, error) {
	return e.claim(ctx, workerID, claimScope{runID: &runID}, limit)
}

// hydrate loads what a worker needs to execute a claimed task: which handler to
// call, what its dependencies produced, and how long it may take.
func (e *Engine) hydrate(ctx context.Context, tx store.Conn, task Task, leaseUntil time.Time) (ClaimedTask, error) {
	var workflowID uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT workflow_id FROM runs WHERE id = $1`, task.RunID).
		Scan(&workflowID); err != nil {
		return ClaimedTask{}, fmt.Errorf("read run %s: %w", task.RunID, store.Classify(err))
	}
	def, err := definition(ctx, tx, workflowID)
	if err != nil {
		return ClaimedTask{}, err
	}
	step, ok := def.Step(task.Name)
	if !ok {
		return ClaimedTask{}, fmt.Errorf(
			"engine: run %s has a task %q that its workflow definition does not declare",
			task.RunID, task.Name)
	}

	inputs, err := dependencyOutputs(ctx, tx, task.RunID, step.DependsOn)
	if err != nil {
		return ClaimedTask{}, err
	}
	timeout := step.Timeout.Duration()
	if timeout <= 0 {
		timeout = e.timing.TaskTimeout
	}
	return ClaimedTask{
		Task:           task,
		RunID:          task.RunID,
		WorkflowName:   def.Name,
		Handler:        step.Handler,
		Inputs:         inputs,
		Timeout:        timeout,
		LeaseExpiresAt: leaseUntil,
	}, nil
}

// dependencyOutputs reads the recorded outputs of the steps a task depends on.
func dependencyOutputs(ctx context.Context, conn store.Conn, runID uuid.UUID, deps []string) (map[string]json.RawMessage, error) {
	if len(deps) == 0 {
		return map[string]json.RawMessage{}, nil
	}
	rows, err := conn.Query(ctx,
		`SELECT task_name, output_ref FROM tasks WHERE run_id = $1 AND task_name = ANY($2)`,
		runID, deps)
	if err != nil {
		return nil, fmt.Errorf("read dependency outputs of run %s: %w", runID, store.Classify(err))
	}
	defer rows.Close()

	out := make(map[string]json.RawMessage, len(deps))
	for rows.Next() {
		var name string
		var output json.RawMessage
		if err := rows.Scan(&name, &output); err != nil {
			return nil, fmt.Errorf("scan dependency output: %w", store.Classify(err))
		}
		out[name] = output
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read dependency outputs of run %s: %w", runID, store.Classify(err))
	}
	return out, nil
}

// StartTask moves a leased task to RUNNING and records the attempt.
//
// The insert into task_attempts is what makes concurrent execution of one
// attempt impossible rather than merely unlikely: the second worker's insert
// violates the primary key and it gets ErrConcurrentAttempt instead of running
// the handler.
func (e *Engine) StartTask(ctx context.Context, workerID uuid.UUID, task Task, handler string) error {
	err := e.inTxHolding(ctx, leaseOf(task), workerID, func(ctx context.Context, tx store.Conn) error {
		now, err := e.held(leaseOf(task), workerID)(ctx, tx)
		if err != nil {
			return fmt.Errorf("start task: %w", err)
		}
		tag, err := tx.Exec(ctx, `
			UPDATE tasks SET status = 'RUNNING', started_at = coalesce(started_at, $2), updated_at = $2
			WHERE id = $1 AND status = 'LEASED'`, task.ID, now)
		if err != nil {
			return fmt.Errorf("start task: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("start task: %w: it has been started", ErrLeaseLost)
		}

		if _, err := tx.Exec(ctx,
			`INSERT INTO task_attempts (task_id, attempt, worker_id, started_at) VALUES ($1, $2, $3, $4)`,
			task.ID, task.Attempt, workerID, now); err != nil {
			if errors.Is(store.Classify(err), store.ErrConflict) {
				return fmt.Errorf("%w: task %s attempt %d", ErrConcurrentAttempt, task.Name, task.Attempt)
			}
			return fmt.Errorf("record attempt: %w", err)
		}

		if _, err := event.Append(ctx, tx, task.RunID, event.TaskStartedPayload{
			Attempt: task.Attempt, Handler: handler,
		}, event.Meta{TaskName: task.Name, WorkerID: &workerID, OccurredAt: now}); err != nil {
			return err
		}
		return e.markRunStarted(ctx, tx, task.RunID, now)
	})
	if err != nil {
		if errors.Is(err, ErrLeaseLost) || errors.Is(err, ErrConcurrentAttempt) {
			return err
		}
		return fmt.Errorf("engine: start task %s of run %s: %w", task.Name, task.RunID, err)
	}
	return nil
}

// markRunStarted moves a run from QUEUED to RUNNING the first time any of its
// tasks starts. The guard on status makes it a no-op afterwards, so it is safe
// to call on every task start.
func (e *Engine) markRunStarted(ctx context.Context, tx store.Conn, runID uuid.UUID, now time.Time) error {
	tag, err := tx.Exec(ctx,
		`UPDATE runs SET status = 'RUNNING', started_at = $1 WHERE id = $2 AND status = 'QUEUED'`,
		now, runID)
	if err != nil {
		return fmt.Errorf("mark run running: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return nil
	}
	_, err = event.Append(ctx, tx, runID, event.RunStartedPayload{}, event.Meta{OccurredAt: now})
	return err
}

func collectTasks(rows interface {
	Next() bool
	Scan(...any) error
	Err() error
	Close()
}) ([]Task, error) {
	defer rows.Close()
	var tasks []Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, fmt.Errorf("scan task: %w", store.Classify(err))
		}
		tasks = append(tasks, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read tasks: %w", store.Classify(err))
	}
	return tasks, nil
}

// retryPolicyFor returns the effective policy for a step.
func retryPolicyFor(def *workflow.Definition, taskName string) retry.Policy {
	return retry.FromWorkflow(def.RetryFor(taskName))
}
