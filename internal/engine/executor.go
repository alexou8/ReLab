package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"github.com/google/uuid"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/alexou8/relab/internal/effect"
	"github.com/alexou8/relab/internal/idem"
	"github.com/alexou8/relab/internal/store"
	"github.com/alexou8/relab/internal/telemetry"
	"github.com/alexou8/relab/sdk"
)

// Executor runs claimed tasks with a handler registry.
//
// It is the shared execution path: `relab run` drives it in process and the
// worker drives it in its own process, so a single-process run and a
// distributed one produce histories with the same shape. Anything that differs
// between them — heartbeats, lease renewal — lives in the worker, not here.
type Executor struct {
	engine   *Engine
	registry *sdk.Registry
	workerID uuid.UUID
	log      *slog.Logger

	// faults, when set, is consulted at each trigger point. It is per-run:
	// see Engine.InjectorFor.
	faults FaultSource
	// holds is what this executor is executing. Copies made by WithFaults share
	// it.
	holds *holds
}

// FaultSource supplies the injector for a run, or nil when the run has no
// scenario. It is an interface so that package engine does not depend on
// package fault's concrete types, which would make the dependency cycle
// fault -> engine -> fault.
type FaultSource interface {
	// For returns the injector for a run, and whether one exists.
	For(ctx context.Context, runID uuid.UUID) (TriggerPoints, error)
}

// TriggerPoints is the part of a fault injector the executor uses.
type TriggerPoints interface {
	// Point evaluates a named trigger point. It returns an error when the fault
	// fails the task, does not return at all when the fault kills the process,
	// and returns nil otherwise.
	Point(ctx context.Context, point string, taskName string, attempt int) error
	// BeforeRecord evaluates the instant between performing an effect and
	// recording it, for the faults that end the process. settle is called first
	// if one is about to. It returns an error only if the process survived.
	BeforeRecord(ctx context.Context, effect, taskName string, attempt int, settle func()) error
	// AfterEffect evaluates the other faults aimed there, with the same contract
	// as Point. A protected effect has been recorded by then.
	AfterEffect(ctx context.Context, effect, taskName string, attempt int) error
	// ShouldDuplicate reports whether a duplicate-delivery fault has fired for
	// this attempt, and is answered once per firing.
	ShouldDuplicate(taskName string, attempt int) bool
}

// NewExecutor returns an Executor acting as the given worker.
func NewExecutor(e *Engine, reg *sdk.Registry, workerID uuid.UUID, log *slog.Logger) *Executor {
	if log == nil {
		log = slog.Default()
	}
	return &Executor{engine: e, registry: reg, workerID: workerID, log: log, holds: newHolds()}
}

// WithFaults returns a copy of the executor that consults a fault source.
func (x *Executor) WithFaults(source FaultSource) *Executor {
	clone := *x
	clone.faults = source
	return &clone
}

// Active is how many attempts the executor is executing.
func (x *Executor) Active() int { return len(x.holds.leases()) }

// Due is when the attempts in execution should all be over, by their own
// timeouts. It is the zero time when there are none, and moves when a task is
// delivered to its handler again. A handler that ignores its context, or an
// outcome that cannot be stored, can make an attempt take longer.
func (x *Executor) Due() time.Time { return x.holds.due() }

// Stop cancels every attempt in execution and any taken on later. It is for a
// process that has no business executing any more, and does not wait: a handler
// is free to ignore its context.
func (x *Executor) Stop(cause error) { x.holds.stop(cause) }

// Renew extends the leases of the attempts in execution and stops those whose
// lease is gone. An error leaves them running, and so does a run that is busy:
// neither is proof that the leases are lost, and if they are, storing the
// outcome will say so.
//
// An attempt whose outcome is recorded has no lease. If it is still being
// delivered again, it is stopped when its run has been cancelled.
func (x *Executor) Renew(ctx context.Context) error {
	if runs := x.holds.delivering(); len(runs) > 0 {
		cancelled, err := x.engine.cancelledAmong(ctx, runs)
		if err != nil {
			return err
		}
		x.holds.cancelled(cancelled)
	}
	leases := x.holds.leases()
	if len(leases) == 0 {
		return nil
	}
	renewed, lost, err := x.engine.RenewLease(ctx, x.workerID, leases)
	for _, lease := range lost {
		if x.holds.lost(lease) {
			x.log.WarnContext(ctx, "lease lost; cancelling the task",
				"task_id", lease.TaskID, "attempt", lease.Attempt)
		}
	}
	if busy := len(leases) - len(renewed) - len(lost); err == nil && ctx.Err() == nil && busy > 0 {
		x.log.WarnContext(ctx, "leases not renewed yet: their runs are busy", "leases", busy)
	}
	return err
}

// The trigger points the executor evaluates. They are strings here rather than
// fault.Point for the dependency reason given on FaultSource; package fault
// owns the canonical list and validates scenario files against it.
const (
	pointAfterTaskLease  = "after-task-lease"
	pointAfterTaskStart  = "after-task-start"
	pointBeforeTaskAck   = "before-task-ack"
	pointAfterTaskFinish = "after-task-finish"
)

// trigger evaluates one point, returning the injected error if the fault fails
// the task. A run with no scenario costs one nil check.
func (x *Executor) trigger(ctx context.Context, runID uuid.UUID, point, taskName string, attempt int) error {
	points, err := x.pointsFor(ctx, runID)
	if err != nil || points == nil {
		return err
	}
	return points.Point(ctx, point, taskName, attempt)
}

// pointsFor returns the run's trigger points, or nil when it has none.
func (x *Executor) pointsFor(ctx context.Context, runID uuid.UUID) (TriggerPoints, error) {
	if x.faults == nil {
		return nil, nil
	}
	return x.faults.For(ctx, runID)
}

// deliver invokes the handler once for an attempt, with a context of its own.
// Every effect the handler begins asks the guard first.
func (x *Executor) deliver(ctx context.Context, handler sdk.Handler, claimed ClaimedTask, may guard) Outcome {
	effects := &ledger{
		engine: x.engine, inner: idem.New(x.engine.db), executions: effect.NewLog(x.engine.db),
		task: claimed.Task, workerID: x.workerID, may: may,
		points: func(ctx context.Context) (TriggerPoints, error) { return x.pointsFor(ctx, claimed.RunID) },
	}
	x.holds.expect(claimed.Lease(), time.Now().Add(claimed.Timeout))
	outcome := x.invoke(ctx, handler, sdk.NewTaskContext(claimed.RunID, claimed.Task.Name,
		claimed.Task.Attempt, x.workerID, claimed.Inputs, effects), claimed)
	// Outside the handler's timeout, and before the task is acknowledged: the
	// run may end with it, and whoever reads the run then has to find what its
	// effects came to.
	effects.settle()
	return outcome
}

// Execute runs one claimed task to completion and records the outcome.
//
// It returns an error only when the outcome could not be recorded. A handler
// that fails is a recorded failure, not an error from Execute: the failure is
// data the system is designed to handle, and returning it here would make every
// caller re-implement the distinction. ErrLeaseLost, also when it was Renew that
// found the lease gone, means the outcome was not this worker's to record.
func (x *Executor) Execute(ctx context.Context, claimed ClaimedTask) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	entry, remove := x.holds.add(claimed.Lease(), claimed.RunID, time.Now().Add(claimed.Timeout), cancel)
	defer remove()

	err := x.execute(ctx, claimed, entry)
	// Whatever it failed on, this is why.
	if cause := context.Cause(ctx); err != nil && cause != nil {
		if errors.Is(cause, ErrLeaseLost) {
			return ErrLeaseLost
		}
		return fmt.Errorf("%w: %w", cause, err)
	}
	return err
}

// complete stores an attempt's outcome.
func (x *Executor) complete(ctx context.Context, entry *hold, claimed ClaimedTask, outcome Outcome) error {
	x.holds.reach(entry, recording)
	if err := x.engine.CompleteTask(ctx, x.workerID, claimed.Task, outcome); err != nil {
		return err
	}
	x.holds.reach(entry, recorded)
	return nil
}

func (x *Executor) execute(ctx context.Context, claimed ClaimedTask, entry *hold) error {
	// One span per attempt, carrying the identifiers that also appear on every
	// log line the attempt produces. A reader who finds a failure in the logs
	// can follow trace_id here, and vice versa.
	ctx, span := telemetry.Tracer().Start(ctx, "task.execute",
		trace.WithSpanKind(trace.SpanKindConsumer),
		trace.WithAttributes(
			attribute.String("relab.run_id", claimed.RunID.String()),
			attribute.String("relab.task_id", claimed.Task.ID.String()),
			attribute.String("relab.task", claimed.Task.Name),
			attribute.String("relab.workflow", claimed.WorkflowName),
			attribute.String("relab.worker_id", x.workerID.String()),
			attribute.String("relab.handler", claimed.Handler),
			attribute.Int("relab.attempt", claimed.Task.Attempt),
		))
	defer span.End()

	held := x.engine.held(claimed.Lease(), x.workerID)
	ctx = withGuard(ctx, held)

	handler, ok := x.registry.Lookup(claimed.Handler)
	if !ok {
		// The workflow was registered against a registry that had this handler
		// and is now being run by a process that does not. Record it as a
		// permanent failure: retrying on this worker will never help, and the
		// dead-letter reason names the missing handler.
		return x.complete(ctx, entry, claimed, Outcome{
			Err:       fmt.Errorf("handler %q is not registered on this worker", claimed.Handler),
			Permanent: true,
		})
	}

	// after-task-lease fires between winning the claim and entering the
	// handler: the window where losing the worker costs nothing, so recovery
	// should be invisible.
	if err := x.trigger(ctx, claimed.RunID, pointAfterTaskLease,
		claimed.Task.Name, claimed.Task.Attempt); err != nil {
		return x.complete(ctx, entry, claimed, Outcome{Err: err})
	}

	if err := x.engine.StartTask(ctx, x.workerID, claimed.Task, claimed.Handler); err != nil {
		// Losing the lease between claim and start is ordinary; the task is
		// already someone else's problem.
		if errors.Is(err, ErrLeaseLost) || errors.Is(err, ErrConcurrentAttempt) {
			return err
		}
		return err
	}

	// after-task-start fires with the task marked RUNNING and the handler about
	// to be entered. This is where worker-crash belongs: the task is in flight,
	// so recovery has to go through lease expiry and the idempotency ledger.
	if err := x.trigger(ctx, claimed.RunID, pointAfterTaskStart,
		claimed.Task.Name, claimed.Task.Attempt); err != nil {
		return x.complete(ctx, entry, claimed, Outcome{Err: err})
	}

	outcome := x.deliver(ctx, handler, claimed, held)
	x.recordOutcome(ctx, span, claimed, outcome)

	// before-task-ack fires after the handler returned and before the outcome
	// is recorded — the window the idempotency ledger exists for. A crash here
	// means the work happened and nothing knows it.
	if err := x.trigger(ctx, claimed.RunID, pointBeforeTaskAck,
		claimed.Task.Name, claimed.Task.Attempt); err != nil && outcome.Err == nil {
		outcome.Err = err
	}
	if outcome.Err == nil {
		// The message the queue hands out twice because the first delivery's
		// acknowledgement was slow. The task is still held, so the journal is
		// open and records what the second delivery was refused.
		x.maybeDeliverTwice(ctx, handler, claimed, held)
	}

	if err := x.complete(ctx, entry, claimed, outcome); err != nil {
		return err
	}
	// The lease went with the outcome. What may still happen depends on the run
	// and the worker alone.
	delivered := x.engine.delivered(claimed.RunID, x.workerID)
	ctx = withGuard(ctx, delivered)

	// The trigger point runs before the duplicate, so FAULT_INJECTED precedes
	// the SIDE_EFFECT_SKIPPED the duplicate causes. The other order put the
	// effect before its cause in the journal, which is exactly the kind of
	// thing someone reading a timeline during an incident should never have to
	// second-guess.
	if err := x.trigger(ctx, claimed.RunID, pointAfterTaskFinish,
		claimed.Task.Name, claimed.Task.Attempt); err != nil {
		// The task is already recorded; a fault here can only be reported.
		x.log.WarnContext(ctx, "fault fired after the task was recorded",
			"run_id", claimed.RunID, "task", claimed.Task.Name, "error", err)
	}

	x.maybeDeliverTwice(ctx, handler, claimed, delivered)
	return nil
}

// invoke calls the handler under its timeout and converts whatever it does —
// return, error, panic, run past its deadline — into an Outcome.
func (x *Executor) invoke(ctx context.Context, handler sdk.Handler, tc *sdk.TaskContext,
	claimed ClaimedTask) (outcome Outcome) {
	start := time.Now()

	// A handler panic must not take down a worker that is holding other tasks,
	// and it must be recorded as a failure of that task rather than disappearing
	// into a process restart.
	defer func() {
		if r := recover(); r != nil {
			outcome = Outcome{
				Err: fmt.Errorf("handler panicked: %v\n%s", r, debug.Stack()),
				// A panic is a bug in the handler, not a transient condition.
				// Retrying it burns the remaining attempts to reach the same
				// line of code.
				Permanent: true,
				Duration:  time.Since(start),
			}
		}
	}()

	runCtx, cancel := context.WithTimeout(ctx, claimed.Timeout)
	defer cancel()

	result, err := handler(runCtx, tc)
	duration := time.Since(start)

	if err != nil {
		// A handler that returns ctx.Err() after its deadline should be
		// reported as a timeout, not as a generic cancellation, because the two
		// have different fixes.
		if errors.Is(err, context.DeadlineExceeded) && runCtx.Err() != nil && ctx.Err() == nil {
			err = fmt.Errorf("task exceeded its %s timeout: %w", claimed.Timeout, err)
		}
		return Outcome{
			Err:       err,
			Permanent: sdk.IsPermanent(err),
			Duration:  duration,
			Artifacts: artifactsOf(tc),
		}
	}
	// A handler that returns nil while its context is done did not finish its
	// work; treating that as success would record an output that was never
	// produced.
	if runCtx.Err() != nil {
		return Outcome{
			Err:      fmt.Errorf("handler returned after its context ended: %w", runCtx.Err()),
			Duration: duration,
		}
	}

	output, err := marshalOutput(result)
	if err != nil {
		return Outcome{Err: err, Permanent: true, Duration: duration}
	}
	return Outcome{Output: output, Artifacts: artifactsOf(tc), Duration: duration}
}

func artifactsOf(tc *sdk.TaskContext) []ArtifactRecord {
	emitted := tc.Artifacts()
	if len(emitted) == 0 {
		return nil
	}
	out := make([]ArtifactRecord, 0, len(emitted))
	for _, a := range emitted {
		out = append(out, ArtifactRecord{
			Name: a.Name, SHA256: a.SHA256, Size: a.Size, ContentType: a.ContentType,
		})
	}
	return out
}

func marshalOutput(result any) (json.RawMessage, error) {
	if result == nil {
		return nil, nil
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return nil, fmt.Errorf("handler output is not JSON-serialisable: %w", err)
	}
	return raw, nil
}

// ledger adapts idem.Ledger to sdk.EffectLedger, adding the two things the SDK
// interface cannot know about: emitting SIDE_EFFECT_SKIPPED when a repeat is
// suppressed, and measuring every execution that was not. The ledger itself has
// no opinion about either.
type ledger struct {
	engine     *Engine
	inner      *idem.Ledger
	executions *effect.Log
	task       Task
	workerID   uuid.UUID
	// may refuses an effect to an attempt that has no say in the task any more.
	may guard
	// points returns the run's trigger points, or nil.
	points func(ctx context.Context) (TriggerPoints, error)

	// finishing has a channel for each outcome still being written, closed once
	// it has been or has been given up on.
	mu        sync.Mutex
	finishing []chan struct{}
}

// Do performs fn at most once per key across every attempt of a task, and
// records the suppression of a repeat in the run's journal.
//
// Between a performed effect and its record in the ledger there is nothing but
// the one fault that ends the process there. Anything else that waits or fails
// at that point causes the very repeat the ledger is there to prevent.
func (l *ledger) Do(ctx context.Context, key string,
	fn func(context.Context) (any, error)) (json.RawMessage, bool, error) {
	performed, survived := false, error(nil)
	result, skipped, err := l.inner.Do(ctx, idem.Key(key), l.task.RunID, l.task.Name,
		func(ctx context.Context) (any, error) {
			value, err := l.measured(ctx, key, true, fn)
			if err == nil {
				performed = true
				survived = l.beforeRecord(ctx, key)
			}
			return value, err
		})
	if err != nil {
		return nil, false, err
	}
	if performed {
		if survived == nil {
			survived = l.afterEffect(ctx, key)
		}
		if survived != nil {
			return nil, false, survived
		}
	}
	if skipped {
		if err := l.engine.appendSideEffectSkipped(ctx, l.task, key, l.may); err != nil {
			return nil, false, err
		}
		metrics, _ := telemetry.Meter()
		metrics.RecordSideEffectSkipped(ctx, l.task.Name)
	}
	return result, skipped, nil
}

// Observe performs fn with nothing protecting it, and measures that it ran.
func (l *ledger) Observe(ctx context.Context, key string,
	fn func(context.Context) (any, error)) (json.RawMessage, error) {
	value, err := l.measured(ctx, key, false, fn)
	if err != nil {
		return nil, err
	}
	if err := l.beforeRecord(ctx, key); err != nil {
		return nil, err
	}
	if err := l.afterEffect(ctx, key); err != nil {
		return nil, err
	}
	return marshalOutput(value)
}

// finishTimeout bounds the write that records an effect's outcome.
const finishTimeout = 5 * time.Second

// measured performs an effect so that every execution leaves a row.
//
// The start is recorded first, and an effect whose start cannot be recorded is
// not performed; nor is one whose worker no longer holds the task, since that is
// the last moment at which it can be prevented. The outcome is the other way
// round: by then the effect has happened, and an attempt that fails or runs out
// of time over a bookkeeping write would cause the very repeat being measured.
// So it is written on the side while the handler goes on, inside Do to record
// the effect in the ledger. If it cannot be written the row stays STARTED, which
// is counted as an execution, so nothing is lost but the certainty.
//
// Neither the outcome nor the ledger's record is fenced; see held for why.
func (l *ledger) measured(ctx context.Context, key string, protected bool,
	fn func(context.Context) (any, error)) (any, error) {
	var id uuid.UUID
	err := l.engine.inTx(ctx, func(ctx context.Context, tx store.Conn) error {
		if _, err := l.may(ctx, tx); err != nil {
			return err
		}
		var err error
		id, err = effect.Begin(ctx, tx, effect.Execution{
			RunID: l.task.RunID, TaskName: l.task.Name, EffectKey: key,
			Attempt: l.task.Attempt, WorkerID: l.workerID, Protected: protected,
		})
		return err
	})
	if err != nil {
		return nil, err
	}

	value, err := fn(ctx)
	status := effect.Performed
	if err != nil {
		status = effect.Failed
	} else if inner, repeated := sdk.IsDeduplicated(value); repeated {
		value, status = inner, effect.Deduplicated
	}
	l.finish(ctx, id, status)
	return value, err
}

// beforeRecord is where a scenario kills the worker between an effect and its
// record, which is the case no ledger can cover. The outcome is waited for
// first: this may be the end of the process, and an effect the provider
// recognised as a repeat would be counted as performed again.
//
// It does not run on the task's time. If the process is not killed, what is left
// of that is for recording the effect. It does need the attempt to be the task's
// still, which the guard sees to when the fault is recorded.
func (l *ledger) beforeRecord(ctx context.Context, key string) error {
	ctx, cancel := context.WithTimeout(withGuard(context.WithoutCancel(ctx), l.may), 2*finishTimeout)
	defer cancel()
	points, err := l.points(ctx)
	if err != nil || points == nil {
		return err
	}
	return points.BeforeRecord(ctx, l.op(key), l.task.Name, l.task.Attempt, l.settle)
}

// afterEffect is where a scenario disturbs an attempt that has had an effect.
func (l *ledger) afterEffect(ctx context.Context, key string) error {
	points, err := l.points(ctx)
	if err != nil || points == nil {
		return err
	}
	return points.AfterEffect(withGuard(ctx, l.may), l.op(key), l.task.Name, l.task.Attempt)
}

func (l *ledger) op(key string) string { return effect.Op(l.task.RunID, l.task.Name, key) }

// finish starts recording an execution's outcome. The effect may have used up
// the task's deadline; its outcome is still worth recording.
func (l *ledger) finish(ctx context.Context, id uuid.UUID, status effect.Status) {
	written := make(chan struct{})
	l.mu.Lock()
	l.finishing = append(l.finishing, written)
	l.mu.Unlock()
	go func() {
		defer close(written)
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finishTimeout)
		defer cancel()
		_ = l.executions.Finish(ctx, id, status)
	}()
}

// settle waits for the outcomes being recorded, each for at most finishTimeout.
func (l *ledger) settle() {
	l.mu.Lock()
	finishing := l.finishing
	l.finishing = nil
	l.mu.Unlock()
	for _, written := range finishing {
		<-written
	}
}

// recordOutcome annotates the span and records the metrics for one attempt.
//
// A failed handler marks the span as an error, because that is what a trace
// backend uses to surface it. ErrLeaseLost is deliberately not an error on the
// span: losing a lease is the system working as designed, and marking it red
// would train readers to ignore red spans.
func (x *Executor) recordOutcome(ctx context.Context, span trace.Span,
	claimed ClaimedTask, outcome Outcome) {
	metrics, err := telemetry.Meter()
	if err != nil {
		// Telemetry setup failing must not stop work; it is diagnostic. The
		// recording methods are nil-safe, so nothing below needs a guard.
		metrics = nil
	}

	status := "succeeded"
	if outcome.Err != nil {
		status = "failed"
		span.SetStatus(codes.Error, truncateError(outcome.Err.Error()))
		span.RecordError(outcome.Err)
		span.SetAttributes(attribute.Bool("relab.permanent", outcome.Permanent))
	} else {
		span.SetStatus(codes.Ok, "")
	}
	span.SetAttributes(
		attribute.Int64("relab.duration_ms", outcome.Duration.Milliseconds()),
		attribute.Int("relab.artifacts", len(outcome.Artifacts)),
	)

	metrics.RecordTaskExecution(ctx, status, claimed.WorkflowName,
		claimed.Task.Name, outcome.Duration.Seconds())
}

// maybeDeliverTwice re-invokes the handler when a duplicate-delivery fault
// applies to this attempt.
//
// This is the fault that exercises the idempotency ledger directly. A real
// duplicate delivery is a message the queue hands out twice: the handler runs
// again, over the same inputs, having already returned. So that is what this
// does — the handler is invoked a second time with a fresh TaskContext at the
// same attempt, and the result is discarded, because the first delivery's is
// the one being recorded.
//
// It deliberately does not go through the state machine. Claiming or starting
// the task again would be refused, correctly, by the very constraints that
// prevent accidental double execution; the point of the fault is to reach the
// handler despite them, which is exactly the position a re-delivered message
// puts you in.
func (x *Executor) maybeDeliverTwice(ctx context.Context, handler sdk.Handler, claimed ClaimedTask, may guard) {
	points, err := x.pointsFor(ctx, claimed.RunID)
	if err != nil || points == nil {
		return
	}
	for points.ShouldDuplicate(claimed.Task.Name, claimed.Task.Attempt) {
		x.log.WarnContext(ctx, "duplicate delivery injected: re-invoking the handler",
			"run_id", claimed.RunID, "task", claimed.Task.Name, "attempt", claimed.Task.Attempt)

		duplicate := x.deliver(ctx, handler, claimed, may)
		if duplicate.Err != nil {
			// The duplicate's failure is not the task's: the first delivery
			// succeeded and is the one that counts. It is logged so a scenario
			// author can see that the second delivery happened and what it did.
			x.log.WarnContext(ctx, "duplicate delivery failed", "error", duplicate.Err)
		}
	}
}
