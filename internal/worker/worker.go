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
	// DrainTimeout is how long a worker lets the tasks in flight go on, counted
	// from when it was told to stop. Zero sets no limit but each task's own
	// timeout.
	DrainTimeout time.Duration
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

// retireTimeout bounds the last write a stopping worker makes. A shutdown that
// hangs on the database is worse than one that leaves the reaper to notice.
const retireTimeout = 5 * time.Second

// lastClaimTimeout bounds a claim that was under way when the worker was told to
// stop, if the drain timeout does not end it earlier.
const lastClaimTimeout = 5 * time.Second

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
		// Not while the old one is still at it: the new one could be handed the
		// very task its handler is busy with.
		if err := w.Run(ctx); !errors.Is(err, engine.ErrWorkerLost) || errors.Is(err, ErrStillExecuting) {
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

// ErrDrainTimeout is why a task was cancelled that a stopping worker had already
// waited for as long as it was told to.
var ErrDrainTimeout = errors.New("the worker is stopping and its drain timeout has passed")

// ErrOverdue is why a task was cancelled that was still in execution, on a worker
// that is stopping, a whole lease after its own timeout.
var ErrOverdue = errors.New("the worker is stopping and the task has outlived its timeout")

// ID returns the worker's identity.
func (w *Worker) ID() uuid.UUID { return w.id }

// Run claims and executes tasks until ctx ends.
//
// It returns nil on a clean shutdown, and engine.ErrWorkerLost if the
// coordinator wrote the worker off, after stopping what it was executing.
//
// Ending ctx stops the claiming and nothing else. The worker goes on renewing its
// leases and reporting itself alive until the tasks in flight are through, or it
// would lose the ones that take longer than a lease, and the last attempt of one
// of those would be dead-lettered by an ordinary redeploy. DrainTimeout limits
// the wait, and so does each task's timeout with a lease duration on top. Tasks
// still going then, and tasks that were taken back, are cancelled and given one
// lease duration to stop. ErrStillExecuting says that one did not, whatever else
// happened: the process has to end before anyone else can safely take over.
func (w *Worker) Run(ctx context.Context) error {
	w.log.InfoContext(ctx, "worker started",
		"concurrency", w.opts.Concurrency, "version", w.opts.Version)

	// alive lasts for as long as the worker has any business with its tasks. It
	// ends early if they are taken from it: whichever loop first hears that the
	// worker is lost ends it for all, and so does a revocation from outside.
	alive, end := context.WithCancelCause(context.WithoutCancel(ctx))
	defer end(nil)
	defer context.AfterFunc(ctx, func() {
		if cause := context.Cause(ctx); errors.Is(cause, ErrRevoked) {
			end(cause)
		}
	})()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); w.heartbeatLoop(alive, end) }()
	go func() { defer wg.Done(); w.renewLoop(alive, end) }()

	// working lasts for as long as there is time for the tasks in flight, a claim
	// that is under way included. The drain timeout runs from the moment the
	// worker is told to stop, so that whoever told it can count on the total.
	working, spent := context.WithCancelCause(alive)
	defer spent(nil)
	leave := sync.OnceFunc(func() {
		if w.opts.DrainTimeout > 0 {
			time.AfterFunc(w.opts.DrainTimeout, func() { spent(ErrDrainTimeout) })
		}
	})
	defer context.AfterFunc(ctx, leave)()

	running := &sync.WaitGroup{}
	w.claimLoop(ctx, working, end, running)
	leave()
	err := w.drain(working, running)
	end(nil)
	wg.Wait()
	if cause := context.Cause(alive); errors.Is(cause, engine.ErrWorkerLost) {
		w.log.ErrorContext(context.WithoutCancel(ctx), "declared lost by the coordinator; stopped",
			"error", cause)
		if err != nil {
			return fmt.Errorf("worker: %w: %w", err, cause)
		}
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

// drain waits for the tasks in flight, and stops them when there is no more
// waiting to be done.
//
// A worker that abandoned them on SIGTERM would make every ordinary redeploy
// produce the same recovery events a crash does.
func (w *Worker) drain(working context.Context, running *sync.WaitGroup) error {
	done := make(chan struct{})
	go func() { defer close(done); running.Wait() }()

	var cause error
	for cause == nil {
		select {
		case <-done:
			return nil
		case <-working.Done():
			// Out of time, or no longer the worker's own, so that nothing they
			// still do can be recorded.
			cause = context.Cause(working)
		case <-time.After(min(w.untilOverdue(), w.timing.LeaseDuration)):
			// Without a drain timeout this is what ends the wait for a handler
			// that ignores its own. It is asked again now and then because the
			// task with the most time may finish first.
			if w.untilOverdue() <= 0 {
				cause = ErrOverdue
			}
		}
	}
	w.log.WarnContext(working, "cancelling the tasks in flight", "reason", cause.Error(),
		"tasks", w.executor.Active())

	// A handler that ignores this is not waited for longer than its lease would
	// have lasted. Until then the leases that are left are kept: nobody else
	// should start on a task this process may still be busy with.
	w.executor.Stop(cause)
	select {
	case <-done:
		return nil
	case <-time.After(w.timing.LeaseDuration):
		w.log.WarnContext(working, ErrStillExecuting.Error(), "tasks", w.executor.Active())
		return ErrStillExecuting
	}
}

// untilOverdue is how long to go on waiting for the tasks in flight before asking
// again. When it is not positive, all of them have had their time and a lease more,
// in which to notice and to have their outcome stored.
func (w *Worker) untilOverdue() time.Duration {
	due := w.executor.Due()
	if due.IsZero() {
		// Between two steps: a task just claimed, or one just finished.
		return 10 * time.Millisecond
	}
	return time.Until(due.Add(w.timing.LeaseDuration))
}

// claimLoop is the worker's main loop: take as much work as there is capacity
// for, run it, repeat. It returns when ctx or working ends, or the run the worker
// is bound to has, and leaves the tasks it started in running.
func (w *Worker) claimLoop(ctx, working context.Context, lost context.CancelCauseFunc, running *sync.WaitGroup) {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	defer context.AfterFunc(working, stop)()

	// A claim that is under way when the worker is told to stop is let finish.
	// Cut off, it might have been committed all the same, and tasks would have
	// been taken that nobody executes.
	claiming, giveUp := context.WithCancel(working)
	defer giveUp()
	defer context.AfterFunc(ctx, func() {
		select {
		case <-claiming.Done():
		case <-time.After(lastClaimTimeout):
			giveUp()
		}
	})()

	// The semaphore bounds concurrency. Claiming only up to the free capacity
	// keeps a busy worker from taking work it cannot start, which would hold
	// leases it is not renewing attention to and slow the whole pool.
	slots := make(chan struct{}, w.opts.Concurrency)

	for ctx.Err() == nil {
		free := w.opts.Concurrency - len(slots)
		if free <= 0 {
			w.backOff(ctx)
			continue
		}

		claimed, err := w.engine.ClaimTasksWithScenario(claiming, w.id,
			w.opts.ScenarioName, w.opts.ScenarioHash, free)
		if err != nil {
			if errors.Is(err, engine.ErrWorkerLost) {
				lost(err)
				return
			}
			if ctx.Err() != nil {
				return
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
				return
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
