package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/config"
	"github.com/alexou8/relab/internal/engine"
	"github.com/alexou8/relab/internal/telemetry"
	"github.com/alexou8/relab/sdk"
)

// Options configures a worker.
type Options struct {
	// Concurrency is how many tasks the worker executes at once. It is also
	// the capacity it reports, which is what the dashboard shows as load.
	Concurrency int
	// Version is recorded on the worker row so a run's history says which
	// build executed it.
	Version string
	// Hostname defaults to the OS hostname.
	Hostname string
	// PollInterval is how long to wait after finding no work. Claiming is a
	// database round trip, so an idle fleet polling too eagerly is pure load.
	PollInterval time.Duration
	Logger       *slog.Logger
	// Faults, when set, injects the scenario a run was started under. A plain
	// `relab worker` leaves it nil and injects nothing.
	Faults engine.FaultSource
	// RunID binds the worker to one run: it claims from no other, and stops by
	// itself once that run has ended.
	RunID *uuid.UUID
	// ScenarioName and ScenarioHash identify the scenario Faults injects. They
	// are what lets an unbound worker claim the runs started under it.
	ScenarioName, ScenarioHash string
}

// Worker executes tasks claimed from the queue.
type Worker struct {
	engine   *engine.Engine
	executor *engine.Executor
	registry *sdk.Registry
	id       uuid.UUID
	opts     Options
	timing   config.Timing
	log      *slog.Logger
}

// retireTimeout bounds the one write a stopping worker makes. A shutdown that
// hangs on the database is worse than one that leaves the reaper to notice.
const retireTimeout = 5 * time.Second

// New registers a worker and returns it ready to run.
func New(ctx context.Context, eng *engine.Engine, reg *sdk.Registry, opts Options) (*Worker, error) {
	if opts.Concurrency <= 0 {
		opts.Concurrency = 4
	}
	if opts.Version == "" {
		opts.Version = "dev"
	}
	if opts.Hostname == "" {
		host, err := os.Hostname()
		if err != nil {
			// A worker without a hostname is still usable; the hostname is for
			// humans reading `relab workers`, not for correctness.
			host = "unknown"
		}
		opts.Hostname = host
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = 200 * time.Millisecond
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}

	id, err := eng.RegisterWorker(ctx, engine.WorkerRegistration{
		Hostname: opts.Hostname,
		Version:  opts.Version,
		Capacity: opts.Concurrency,
		RunID:    opts.RunID,
	})
	if err != nil {
		return nil, err
	}
	log := opts.Logger.With("worker_id", id, "hostname", opts.Hostname)
	executor := engine.NewExecutor(eng, reg, id, log)
	if opts.Faults != nil {
		executor = executor.WithFaults(opts.Faults)
	}
	return &Worker{
		engine:   eng,
		executor: executor,
		registry: reg,
		id:       id,
		opts:     opts,
		timing:   eng.Timing(),
		log:      log,
	}, nil
}

// Serve runs a worker until ctx ends, or until the run it is bound to does.
//
// A worker the coordinator has declared lost starts again as a new one. Its old
// identity is spent: the tasks it held belong to others, and coming back as the
// same worker would leave two of them believing in one lease. The process is
// evidently alive, though, and a machine that was suspended for a minute should
// not leave the pool a worker short until someone restarts it.
func Serve(ctx context.Context, eng *engine.Engine, reg *sdk.Registry, opts Options) error {
	for ctx.Err() == nil {
		w, err := New(ctx, eng, reg, opts)
		if err != nil {
			return err
		}
		if err := w.Run(ctx); !errors.Is(err, engine.ErrWorkerLost) {
			return err
		}
		w.log.WarnContext(ctx, "registering again as a new worker")
	}
	return nil
}

// ErrRevoked, as the cause of the context given to Run or Serve ending, says that
// the work in hand is not to be finished: its leases have been revoked. Ending
// the context for any other reason lets the tasks in flight finish.
var ErrRevoked = errors.New("the worker's tasks have been taken back")

// ErrStillExecuting reports that a handler went on after its context was
// cancelled. A goroutine cannot be stopped from outside, so whatever effects it
// is still going to have, only the end of the process prevents.
var ErrStillExecuting = errors.New("a handler is ignoring its cancelled context")

// takenBack reports whether ctx ended because the worker's tasks are no longer
// its own.
func takenBack(ctx context.Context) bool {
	cause := context.Cause(ctx)
	return errors.Is(cause, engine.ErrWorkerLost) || errors.Is(cause, ErrRevoked)
}

// ID returns the worker's identity.
func (w *Worker) ID() uuid.UUID { return w.id }

// Run claims and executes tasks until ctx ends.
//
// It returns nil on a clean shutdown, and engine.ErrWorkerLost if the
// coordinator wrote the worker off, after stopping what it was executing.
// Shutdown waits for the tasks in flight, each of which its own timeout bounds.
// If they were taken back instead they are cancelled and given one lease
// duration to stop; ErrStillExecuting says that one did not.
func (w *Worker) Run(ctx context.Context) error {
	w.log.InfoContext(ctx, "worker started",
		"concurrency", w.opts.Concurrency, "version", w.opts.Version)

	// Whichever loop first hears that the worker is lost ends the others.
	loops, stopLoops := context.WithCancelCause(ctx)
	defer stopLoops(nil)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); w.heartbeatLoop(loops, stopLoops) }()
	go func() { defer wg.Done(); w.renewLoop(loops, stopLoops) }()

	err := w.claimLoop(loops, stopLoops)
	// The loop also ends when a bound worker's run does, with nothing cancelled.
	stopLoops(nil)
	wg.Wait()
	if cause := context.Cause(loops); errors.Is(cause, engine.ErrWorkerLost) {
		w.log.ErrorContext(context.WithoutCancel(ctx), "declared lost by the coordinator; stopped",
			"error", cause)
		return fmt.Errorf("worker: %w", cause)
	}

	// The shutdown context is already cancelled by the time this runs — that is
	// what ended the loop — so retiring gets a fresh one with a short deadline.
	// It is best-effort by design: if the process is being killed rather than
	// asked to stop, the reaper's LOST path is the one that runs, and that is
	// the path that has to work anyway.
	stopping, cancel := context.WithTimeout(context.WithoutCancel(ctx), retireTimeout)
	defer cancel()
	if retireErr := w.engine.RetireWorker(stopping, w.id); retireErr != nil {
		w.log.WarnContext(stopping, "could not record clean shutdown; "+
			"the reaper will declare this worker lost instead", "error", retireErr)
	}

	w.log.InfoContext(context.WithoutCancel(ctx), "worker stopped")
	return err
}

// claimLoop is the worker's main loop: take as much work as there is capacity
// for, run it, repeat.
func (w *Worker) claimLoop(ctx context.Context, lost context.CancelCauseFunc) (err error) {
	// The semaphore bounds concurrency. Claiming only up to the free capacity
	// keeps a busy worker from taking work it cannot start, which would hold
	// leases it is not renewing attention to and slow the whole pool.
	slots := make(chan struct{}, w.opts.Concurrency)
	var running sync.WaitGroup

	// Shutdown waits for the tasks already in flight. A worker that abandoned
	// them on SIGTERM would make every ordinary redeploy produce the same
	// recovery events a crash does, which is a lot of noise for no benefit.
	//
	// Tasks that are no longer the worker's own are stopped. A handler that
	// ignores that is not waited for longer than its lease would have lasted:
	// nothing it still does can be recorded.
	defer func() {
		done := make(chan struct{})
		go func() { defer close(done); running.Wait() }()
		if !takenBack(ctx) {
			<-done
			return
		}
		w.executor.Stop(context.Cause(ctx))
		select {
		case <-done:
		case <-time.After(w.timing.LeaseDuration):
			w.log.WarnContext(ctx, ErrStillExecuting.Error(), "tasks", w.executor.Active())
			err = ErrStillExecuting
		}
	}()

	for {
		if ctx.Err() != nil {
			return nil
		}

		free := w.opts.Concurrency - len(slots)
		if free <= 0 {
			w.backOff(ctx)
			continue
		}

		claimed, err := w.engine.ClaimTasksWithScenario(ctx, w.id,
			w.opts.ScenarioName, w.opts.ScenarioHash, free)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if errors.Is(err, engine.ErrWorkerLost) {
				lost(err)
				return nil
			}
			// A claim failure is usually the database being briefly
			// unreachable. Log it and back off rather than exiting: a worker
			// that dies on a transient error turns a blip into a recovery
			// event for every task it was holding.
			w.log.ErrorContext(ctx, "claim failed", "error", err)
			w.backOff(ctx)
			continue
		}

		if len(claimed) == 0 {
			if w.runEnded(ctx) {
				return nil
			}
			w.backOff(ctx)
			continue
		}

		for _, task := range claimed {
			slots <- struct{}{}
			running.Add(1)
			go func(task engine.ClaimedTask) {
				defer running.Done()
				defer func() { <-slots }()
				w.execute(ctx, task)
			}(task)
		}
	}
}

// runEnded reports whether the run this worker is bound to is over. An error is
// treated as "not yet": the next poll asks again.
func (w *Worker) runEnded(ctx context.Context) bool {
	if w.opts.RunID == nil {
		return false
	}
	run, err := w.engine.RunByID(ctx, *w.opts.RunID)
	return err == nil && run.Status.Terminal()
}

func (w *Worker) execute(ctx context.Context, task engine.ClaimedTask) {
	log := w.log.With("run_id", task.RunID, "task", task.Task.Name, "attempt", task.Task.Attempt)

	// Execution is detached from the shutdown context's cancellation but keeps
	// its values. A task cancelled the instant a worker receives SIGTERM would
	// be recorded as failed when nothing was wrong with it; letting it run to
	// its own timeout is both faster and more truthful, and the process exits
	// when it finishes.
	//
	// It is deliberately NOT bounded by the lease deadline. The lease is a
	// claim the renewal loop keeps alive, not a budget for the work: binding
	// execution to the deadline the task was claimed under would make renewal
	// pointless and would guarantee failure for any task that takes longer than
	// one lease. The step's own timeout bounds the work, and the executor cancels
	// it when the lease is lost or the worker's tasks are taken back.
	execCtx := context.WithoutCancel(ctx)
	if err := w.executor.Execute(execCtx, task); err != nil {
		switch {
		case errors.Is(err, engine.ErrLeaseLost):
			// The reaper decided this worker was gone and handed the task on.
			// Discarding the result is correct: the newer attempt owns it.
			log.WarnContext(execCtx, "lease lost, discarding result")
		case errors.Is(err, engine.ErrConcurrentAttempt):
			// Two workers on one attempt is a scheduler bug, not a transient
			// condition. It is logged at error level and counted, so it cannot
			// be missed: duplicate_executions_total should always be zero, and
			// a non-zero value means something is wrong rather than busy.
			log.ErrorContext(execCtx, "another worker is executing this attempt", "error", err)
			metrics, _ := telemetry.Meter()
			metrics.RecordDuplicateExecution(execCtx, task.Task.Name)
		default:
			log.ErrorContext(execCtx, "failed to record task outcome", "error", err)
		}
		return
	}
	log.DebugContext(execCtx, "task finished")
}

// heartbeatLoop tells the coordinator this worker is alive.
//
// It runs independently of execution so that a blocked handler cannot make a
// healthy worker look dead. A worker that has been declared LOST stops: its
// leases are gone, and continuing to claim under an identity the coordinator
// has written off would put two workers on the same tasks.
func (w *Worker) heartbeatLoop(ctx context.Context, lost context.CancelCauseFunc) {
	ticker := time.NewTicker(w.timing.HeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := w.engine.Heartbeat(ctx, w.id, w.executor.Active()); err != nil {
				if errors.Is(err, engine.ErrWorkerLost) {
					lost(err)
					return
				}
				if ctx.Err() == nil {
					w.log.WarnContext(ctx, "heartbeat failed", "error", err)
				}
			}
		}
	}
}

// renewLoop extends the leases on the tasks this worker holds, and stops work on
// the ones it could not keep.
//
// The interval is at most half the lease duration — config.Timing.Validate
// enforces it — so a single failed renewal does not cost the worker its task.
// A task that was not renewed has been handed to another worker, or will be;
// stopping it here frees the slot immediately instead of spending the rest of
// the handler's timeout on a result that will be discarded.
func (w *Worker) renewLoop(ctx context.Context, lost context.CancelCauseFunc) {
	ticker := time.NewTicker(w.timing.LeaseRenewInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			err := w.executor.Renew(ctx)
			if errors.Is(err, engine.ErrWorkerLost) {
				lost(err)
				return
			}
			if err != nil && ctx.Err() == nil {
				w.log.WarnContext(ctx, "lease renewal failed", "error", err)
			}
		}
	}
}

// backOff waits out one poll interval, or returns at once when the worker is
// shutting down. The next loop iteration checks ctx.Err().
func (w *Worker) backOff(ctx context.Context) {
	timer := time.NewTimer(w.opts.PollInterval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}
