package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/alexou8/relab/sdk"
)

// LocalRunner drives a run to completion inside one process.
//
// It exists so that `relab run` works without a worker pool — a reviewer's
// first command should not require three terminals — and so that the engine's
// operations have a driver that is easy to reason about in tests. It uses the
// same claim, start and complete operations a worker uses, so a run driven here
// and a run driven by the pool differ in timing, not in what they record.
type LocalRunner struct {
	engine   *Engine
	executor *Executor
	workerID uuid.UUID
	log      *slog.Logger

	// pollInterval is how long to wait when there is nothing runnable but the
	// run is not finished — which happens while a retry's backoff elapses.
	pollInterval time.Duration

	// executing is the task being executed, nil between tasks. The loop that
	// keeps its lease reads it from another goroutine.
	mu        sync.Mutex
	executing *localTask
}

// localTask is a task in flight and the means to stop it.
type localTask struct {
	id   uuid.UUID
	stop context.CancelCauseFunc
}

// DriveWithFaults creates an in-process runner with a fault source attached and
// drives a run to completion.
//
// It is what `relab test` uses: one process, one run, faults injected at the
// executor's trigger points. A scenario whose faults kill the worker process
// cannot be run this way — the process being killed is this one — and those
// scenarios are run against a worker pool instead.
func (e *Engine) DriveWithFaults(ctx context.Context, runID uuid.UUID, reg *sdk.Registry,
	faults FaultSource) error {
	// Bound to the run, which is what lets it claim from an exclusive one.
	runner, err := newLocalRunner(ctx, e, reg, nil, &runID)
	if err != nil {
		return err
	}
	defer runner.Close(ctx)
	runner.executor = runner.executor.WithFaults(faults)
	if _, err := runner.Run(ctx, runID); err != nil {
		return err
	}
	return nil
}

// NewLocalRunner registers an in-process worker and returns a runner.
func NewLocalRunner(ctx context.Context, e *Engine, reg *sdk.Registry, log *slog.Logger) (*LocalRunner, error) {
	return newLocalRunner(ctx, e, reg, log, nil)
}

func newLocalRunner(ctx context.Context, e *Engine, reg *sdk.Registry, log *slog.Logger,
	runID *uuid.UUID) (*LocalRunner, error) {
	if log == nil {
		log = slog.Default()
	}
	workerID, err := e.RegisterWorker(ctx, WorkerRegistration{
		Hostname: "in-process",
		Version:  "local",
		Capacity: 1,
		RunID:    runID,
	})
	if err != nil {
		return nil, err
	}
	r := &LocalRunner{
		engine:       e,
		workerID:     workerID,
		log:          log,
		pollInterval: 50 * time.Millisecond,
	}
	r.executor = NewExecutor(e, reg, workerID, log).
		WithRecorded(func(uuid.UUID) { r.setExecuting(nil) })
	return r, nil
}

// WorkerID returns the identity this runner claims tasks as.
func (r *LocalRunner) WorkerID() uuid.UUID { return r.workerID }

// Close retires the runner's worker.
//
// Without it every `relab run` left behind a worker row that the reaper would
// declare LOST some seconds later, so a table meant to show which workers had
// died filled up with processes that had simply finished. It is best-effort:
// the caller has its answer already, and a runner whose process is killed
// leaves the same row the reaper has always handled.
func (r *LocalRunner) Close(ctx context.Context) {
	stopping, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := r.engine.RetireWorker(stopping, r.workerID); err != nil {
		r.log.WarnContext(stopping, "could not retire the in-process worker; "+
			"the reaper will declare it lost instead", "worker_id", r.workerID, "error", err)
	}
}

// Run drives a run until it reaches a terminal state, and returns it.
//
// It claims only tasks belonging to the given run, so running one workflow
// locally does not consume work that a worker pool is meant to handle.
//
// The runner heartbeats and renews its lease like any other worker. It shares
// its database with a control plane more often than not, and one that saw a
// silent worker would take the task away in the middle of it.
func (r *LocalRunner) Run(ctx context.Context, runID uuid.UUID) (Run, error) {
	ctx, stop := context.WithCancelCause(ctx)
	kept := make(chan struct{})
	go func() { defer close(kept); r.keepAlive(ctx, stop) }()
	defer func() { stop(nil); <-kept }()

	run, err := r.drive(ctx, runID)
	if cause := context.Cause(ctx); err != nil && errors.Is(cause, ErrWorkerLost) {
		// Whatever it was doing failed because of this.
		return Run{}, fmt.Errorf("engine: run %s was being executed in this process: %w", runID, cause)
	}
	return run, err
}

func (r *LocalRunner) drive(ctx context.Context, runID uuid.UUID) (Run, error) {
	for {
		if err := ctx.Err(); err != nil {
			return Run{}, fmt.Errorf("engine: run %s interrupted: %w", runID, err)
		}

		run, err := r.engine.RunByID(ctx, runID)
		if err != nil {
			return Run{}, err
		}
		if run.Status.Terminal() {
			return run, nil
		}

		// A due retry has to be promoted before it can be claimed. In a
		// deployed system the reaper does this; here the runner does it itself
		// so that `relab run` needs nothing else running.
		if _, err := r.engine.promoteDueRetries(ctx, &runID, 100); err != nil {
			return Run{}, err
		}

		claimed, err := r.engine.ClaimTasksForRun(ctx, r.workerID, runID, 1)
		if err != nil {
			return Run{}, err
		}
		if len(claimed) == 0 {
			// Nothing runnable. Usually a backoff is elapsing, but it can also
			// mean the run cannot progress at all — a task stranded in a state
			// nothing will move it out of. Polling such a run forever makes a
			// bug indistinguishable from slowness, so it is reported.
			progress, err := r.engine.RunProgress(ctx, runID)
			if err != nil {
				return Run{}, err
			}
			if progress.Stalled() {
				return Run{}, fmt.Errorf(
					"engine: run %s is stalled: %d of %d tasks are unfinished but none is "+
						"runnable, in flight, or waiting on a retry",
					runID, progress.Total-progress.Terminal, progress.Total)
			}
			if err := sleep(ctx, r.pollInterval); err != nil {
				return Run{}, fmt.Errorf("engine: run %s interrupted: %w", runID, err)
			}
			continue
		}

		for _, task := range claimed {
			if err := r.execute(ctx, task); err != nil {
				// Losing a lease in a single-process run means the reaper
				// intervened, which is legitimate. Anything else is fatal to
				// this call.
				if errors.Is(err, ErrLeaseLost) {
					r.log.WarnContext(ctx, "lease lost during local execution",
						"run_id", runID, "task", task.Task.Name)
					continue
				}
				return Run{}, err
			}
		}
	}
}

// execute runs one task, reporting ErrLeaseLost if it was stopped because
// keepAlive found its lease gone.
func (r *LocalRunner) execute(ctx context.Context, task ClaimedTask) error {
	taskCtx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	r.setExecuting(&localTask{id: task.Task.ID, stop: stop})
	defer r.setExecuting(nil)

	err := r.executor.Execute(taskCtx, task)
	if cause := context.Cause(taskCtx); err != nil && errors.Is(cause, ErrLeaseLost) {
		return cause
	}
	return err
}

func (r *LocalRunner) setExecuting(task *localTask) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.executing = task
}

func (r *LocalRunner) current() *localTask {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.executing
}

// keepAlive heartbeats and renews the lease of the task in flight until ctx
// ends. It stops the runner if its worker has been declared lost, and only the
// task if just the lease is gone. Any other error is a database that may answer
// the next time.
func (r *LocalRunner) keepAlive(ctx context.Context, stop context.CancelCauseFunc) {
	beat := time.NewTicker(r.engine.timing.HeartbeatInterval)
	defer beat.Stop()
	renew := time.NewTicker(r.engine.timing.LeaseRenewInterval)
	defer renew.Stop()
	for {
		var err error
		select {
		case <-ctx.Done():
			return
		case <-beat.C:
			active := 0
			if r.current() != nil {
				active = 1
			}
			err = r.engine.Heartbeat(ctx, r.workerID, active)
		case <-renew.C:
			task := r.current()
			if task == nil {
				continue
			}
			var renewed []uuid.UUID
			renewed, err = r.engine.RenewLease(ctx, r.workerID, []uuid.UUID{task.id})
			if err == nil && len(renewed) == 0 {
				task.stop(ErrLeaseLost)
			}
		}
		switch {
		case errors.Is(err, ErrWorkerLost):
			stop(err)
			return
		case err != nil && ctx.Err() == nil:
			r.log.WarnContext(ctx, "could not show that the in-process worker is alive",
				"worker_id", r.workerID, "error", err)
		}
	}
}

// sleep waits for d, or returns early when ctx ends.
func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
