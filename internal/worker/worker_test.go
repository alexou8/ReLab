package worker_test

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/config"
	"github.com/alexou8/relab/internal/engine"
	"github.com/alexou8/relab/internal/event"
	"github.com/alexou8/relab/internal/store"
	"github.com/alexou8/relab/internal/testsupport"
	"github.com/alexou8/relab/internal/worker"
	"github.com/alexou8/relab/internal/workflow"
	"github.com/alexou8/relab/sdk"
)

// TestALostWorkerStopsAndComesBackAsANewOne declares a working worker lost
// behind its back, which is what happens to one whose machine was suspended. It
// has to stop the task it no longer owns and to be of use again, under an
// identity the coordinator has not written off.
func TestALostWorkerStopsAndComesBackAsANewOne(t *testing.T) {
	db := testsupport.DB(t)
	ctx, stop := context.WithTimeout(context.Background(), 30*time.Second)
	defer stop()
	timing := config.Timing{
		LeaseDuration: time.Second, LeaseRenewInterval: 200 * time.Millisecond,
		HeartbeatInterval: 100 * time.Millisecond, SuspectAfterBeats: 10, LostAfterBeats: 20,
		ReaperInterval: 50 * time.Millisecond, TaskTimeout: 20 * time.Second,
	}
	eng, err := engine.New(db, engine.Options{Timing: timing, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}

	var stopped atomic.Bool
	ran := make(chan uuid.UUID, 10)
	reg := sdk.NewRegistry()
	reg.MustHandle("work", func(ctx context.Context, tc *sdk.TaskContext) (any, error) {
		ran <- tc.WorkerID
		if tc.Attempt > 1 {
			return "done", nil
		}
		<-ctx.Done()
		stopped.Store(true)
		return nil, ctx.Err()
	})
	def, err := workflow.Parse([]byte("name: lost\nversion: 1\nsteps:\n  - {name: work, handler: work}\n"), reg.Set())
	if err != nil {
		t.Fatal(err)
	}
	wf, err := eng.RegisterWorkflow(ctx, def)
	if err != nil {
		t.Fatal(err)
	}
	run, err := eng.CreateRun(ctx, wf, def, engine.CreateRunOptions{})
	if err != nil {
		t.Fatal(err)
	}

	serving, leave := context.WithCancel(ctx)
	served := make(chan error, 1)
	go func() {
		served <- worker.Serve(serving, eng, reg, worker.Options{
			Concurrency: 1, PollInterval: 20 * time.Millisecond, Logger: slog.New(slog.DiscardHandler),
		})
	}()
	first := <-ran
	if _, err := db.Conn().Exec(ctx, `UPDATE workers SET status = 'LOST' WHERE id = $1`, first); err != nil {
		t.Fatal(err)
	}
	go func() { _ = engine.NewCoordinator(eng, slog.New(slog.DiscardHandler)).Run(serving) }()

	select {
	case second := <-ran:
		if second == first {
			t.Error("the lost worker executed another attempt under its old identity")
		}
		if !stopped.Load() {
			t.Error("the first attempt was still running when the second started")
		}
	case <-ctx.Done():
		t.Fatal("the process never executed anything again")
	}
	for {
		got, err := eng.RunByID(ctx, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status.Terminal() {
			if got.Status != engine.RunSucceeded {
				t.Errorf("the run ended %s", got.Status)
			}
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	leave()
	if err := <-served; err != nil {
		t.Errorf("Serve returned %v after a clean shutdown", err)
	}
}

// drained is a worker executing the only attempt a task has, with a coordinator
// ready to recover it.
type drained struct {
	t       *testing.T
	ctx     context.Context
	db      *store.DB
	eng     *engine.Engine
	reg     *sdk.Registry
	run     engine.Run
	served  chan error
	sigterm context.CancelFunc
}

// drainTiming has a lease that a draining worker has to renew several times.
var drainTiming = config.Timing{
	LeaseDuration: 600 * time.Millisecond, LeaseRenewInterval: 100 * time.Millisecond,
	HeartbeatInterval: 100 * time.Millisecond, SuspectAfterBeats: 3, LostAfterBeats: 6,
	ReaperInterval: 50 * time.Millisecond, TaskTimeout: 20 * time.Second,
}

func newDrained(t *testing.T, handler sdk.Handler, limit time.Duration) *drained {
	t.Helper()
	d := prepareDrained(t, drainTiming, handler)
	d.start(limit)
	return d
}

// prepareDrained has the run and the coordinator, and leaves it to the test when
// to start the worker.
func prepareDrained(t *testing.T, timing config.Timing, handler sdk.Handler) *drained {
	t.Helper()
	ctx, stop := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(stop)
	quiet := slog.New(slog.DiscardHandler)
	d := &drained{t: t, ctx: ctx, db: testsupport.DB(t), served: make(chan error, 1)}
	var err error
	if d.eng, err = engine.New(d.db, engine.Options{Timing: timing, Logger: quiet}); err != nil {
		t.Fatal(err)
	}
	reg := sdk.NewRegistry()
	d.reg = reg
	reg.MustHandle("work", handler)
	def, err := workflow.Parse([]byte("name: drained\nversion: 1\nsteps:\n"+
		"  - {name: work, handler: work, retry: {max_attempts: 1}}\n"), reg.Set())
	if err != nil {
		t.Fatal(err)
	}
	wf, err := d.eng.RegisterWorkflow(ctx, def)
	if err != nil {
		t.Fatal(err)
	}
	if d.run, err = d.eng.CreateRun(ctx, wf, def, engine.CreateRunOptions{}); err != nil {
		t.Fatal(err)
	}
	go func() { _ = engine.NewCoordinator(d.eng, quiet).Run(ctx) }()
	return d
}

func (d *drained) start(limit time.Duration) {
	var serving context.Context
	serving, d.sigterm = context.WithCancel(d.ctx)
	go func() {
		d.served <- worker.Serve(serving, d.eng, d.reg, worker.Options{
			Concurrency: 1, PollInterval: 20 * time.Millisecond, DrainTimeout: limit,
			Logger: slog.New(slog.DiscardHandler),
		})
	}()
}

// hold locks the run until release is called.
func (d *drained) hold() (release func()) {
	d.t.Helper()
	held, stop, freed := make(chan error, 1), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(freed)
		_ = d.db.InTx(d.ctx, func(ctx context.Context, tx store.Conn) error {
			_, err := tx.Exec(ctx, `SELECT 1 FROM runs WHERE id = $1 FOR UPDATE`, d.run.ID)
			held <- err
			<-stop
			return err
		})
	}()
	release = sync.OnceFunc(func() { close(stop); <-freed })
	d.t.Cleanup(release)
	if err := <-held; err != nil {
		d.t.Fatal(err)
	}
	return release
}

// waitForAClaim returns once a session is waiting for the lock on a run. Only the
// claim can be: there is nothing yet to renew, complete or recover.
func (d *drained) waitForAClaim() {
	d.t.Helper()
	for {
		var waiting bool
		if err := d.db.Conn().QueryRow(d.ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_stat_activity
				WHERE datname = current_database() AND wait_event_type = 'Lock'
				  AND query LIKE '%FROM runs WHERE id%FOR NO KEY UPDATE%'
			)`).Scan(&waiting); err != nil {
			d.t.Fatalf("no claim ever waited: %v", err)
		}
		if waiting {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// returned waits for Serve to return and fails the test if it takes too long.
func (d *drained) returned(limit time.Duration) error {
	d.t.Helper()
	select {
	case err := <-d.served:
		return err
	case <-time.After(limit):
		d.t.Fatalf("the worker had not left %s after it was told to", limit)
		return nil
	}
}

// journal returns what happened in the run, and how it stands.
func (d *drained) journal() ([]event.Type, engine.RunStatus) {
	d.t.Helper()
	run, err := d.eng.RunByID(d.ctx, d.run.ID)
	if err != nil {
		d.t.Fatal(err)
	}
	events, err := d.eng.Events(d.ctx, d.run.ID)
	if err != nil {
		d.t.Fatal(err)
	}
	types := make([]event.Type, 0, len(events))
	for _, e := range events {
		types = append(types, e.Type)
	}
	return types, run.Status
}

// TestAStoppingWorkerKeepsWhatItIsExecuting is an ordinary redeploy during a task
// that takes several leases. The worker used to stop renewing the moment it was
// told to leave, so the task was taken from it, and this one, which has no second
// attempt, was dead-lettered while its handler was about to succeed.
func TestAStoppingWorkerKeepsWhatItIsExecuting(t *testing.T) {
	started := make(chan struct{})
	var deliveries atomic.Int32
	d := newDrained(t, func(ctx context.Context, _ *sdk.TaskContext) (any, error) {
		if deliveries.Add(1) == 1 {
			close(started)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(3 * drainTiming.LeaseDuration):
			return "done", nil
		}
	}, 0)
	<-started
	d.sigterm()
	if err := <-d.served; err != nil {
		t.Errorf("Serve returned %v", err)
	}
	types, status := d.journal()
	if status != engine.RunSucceeded || deliveries.Load() != 1 {
		t.Errorf("the run is %s after %d deliveries, want SUCCEEDED after 1", status, deliveries.Load())
	}
	for _, unwanted := range []event.Type{event.TaskLeaseExpired, event.WorkerLost, event.TaskDeadLettered} {
		if slices.Contains(types, unwanted) {
			t.Errorf("an orderly shutdown left %s in the journal: %v", unwanted, types)
		}
	}
}

// TestAClaimUnderWayIsExecuted tells a worker to leave while it is waiting to be
// given a task. Whether a claim cut off there was committed cannot be known, and
// one that was would have used up the task's only attempt.
func TestAClaimUnderWayIsExecuted(t *testing.T) {
	var deliveries atomic.Int32
	d := prepareDrained(t, drainTiming, func(context.Context, *sdk.TaskContext) (any, error) {
		deliveries.Add(1)
		return "done", nil
	})
	release := d.hold()
	d.start(0)
	d.waitForAClaim()
	d.sigterm()
	// Seen again, so it was not the signal that ended the wait.
	d.waitForAClaim()
	if n := deliveries.Load(); n != 0 {
		t.Fatalf("%d deliveries from a run that is locked", n)
	}
	release()
	if err := <-d.served; err != nil {
		t.Errorf("Serve returned %v", err)
	}
	if types, status := d.journal(); status != engine.RunSucceeded || deliveries.Load() != 1 {
		t.Errorf("the run is %s after %d deliveries: %v", status, deliveries.Load(), types)
	}
}

// TestTheDrainTimeoutEndsTheWait: past the limit a handler is cancelled, and one
// that takes no notice is given a lease's time before the worker leaves without
// it.
func TestTheDrainTimeoutEndsTheWait(t *testing.T) {
	for name, stubborn := range map[string]bool{"cooperative": false, "stubborn": true} {
		t.Run(name, func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			defer close(release)
			var cause atomic.Value
			d := newDrained(t, func(ctx context.Context, _ *sdk.TaskContext) (any, error) {
				close(started)
				<-ctx.Done()
				cause.Store(context.Cause(ctx))
				if stubborn {
					<-release
				}
				return nil, ctx.Err()
			}, 200*time.Millisecond)
			<-started
			d.sigterm()
			var want error
			if stubborn {
				want = worker.ErrStillExecuting
			}
			if err := <-d.served; !errors.Is(err, want) {
				t.Errorf("Serve returned %v, want %v", err, want)
			}
			if got, _ := cause.Load().(error); !errors.Is(got, worker.ErrDrainTimeout) {
				t.Errorf("the handler was cancelled because %v, want ErrDrainTimeout", got)
			}
			// Given back at once, for the next sweep to hand on.
			if types, _ := d.journal(); !slices.Contains(types, event.WorkerLost) {
				t.Errorf("the task was not released: %v", types)
			}
		})
	}
}

// TestTheDrainTimeoutCountsFromTheRequest has the worker told to stop while it is
// waiting to be given a task. The wait and the task share one timeout, or the
// process that was given so long to leave is killed in the middle of it.
func TestTheDrainTimeoutCountsFromTheRequest(t *testing.T) {
	const limit = time.Second
	timing := drainTiming
	timing.LeaseDuration = 5 * time.Second
	t.Run("the claim never ends", func(t *testing.T) {
		d := prepareDrained(t, timing, func(context.Context, *sdk.TaskContext) (any, error) { return "done", nil })
		d.hold()
		d.start(limit)
		d.waitForAClaim()
		d.sigterm()
		if err := d.returned(3 * limit); err != nil {
			t.Errorf("Serve returned %v", err)
		}
	})
	t.Run("the claim takes most of it", func(t *testing.T) {
		cancelled := make(chan time.Time, 1)
		d := prepareDrained(t, timing, func(ctx context.Context, _ *sdk.TaskContext) (any, error) {
			<-ctx.Done()
			cancelled <- time.Now()
			return nil, ctx.Err()
		})
		release := d.hold()
		d.start(limit)
		d.waitForAClaim()
		d.sigterm()
		told := time.Now()
		time.Sleep(limit * 7 / 10)
		release()
		select {
		case at := <-cancelled:
			if took := at.Sub(told); took > limit*14/10 {
				t.Errorf("the handler was cancelled %s after the request, want %s", took, limit)
			}
		case <-time.After(5 * limit):
			t.Error("the handler was never cancelled")
		}
	})
}

// TestAStuckHandlerDoesNotKeepAWorkerForever: no drain timeout means that a task
// has as long as its own timeout allows, not that a handler which ignores that
// too is waited for, and its lease renewed, until someone kills the process.
func TestAStuckHandlerDoesNotKeepAWorkerForever(t *testing.T) {
	timing := drainTiming
	timing.TaskTimeout = 500 * time.Millisecond
	started, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	d := prepareDrained(t, timing, func(context.Context, *sdk.TaskContext) (any, error) {
		close(started)
		<-release
		return nil, errors.New("too late")
	})
	d.start(0)
	<-started
	d.sigterm()
	if err := d.returned(timing.TaskTimeout + 2*timing.LeaseDuration + 3*time.Second); !errors.Is(err, worker.ErrStillExecuting) {
		t.Errorf("Serve returned %v, want ErrStillExecuting", err)
	}
	if types, _ := d.journal(); !slices.Contains(types, event.WorkerLost) {
		t.Errorf("the task was not released: %v", types)
	}
}

// TestALostWorkerDoesNotComeBackWhileItsHandlerRuns: the handler takes no notice of
// being cancelled. A new worker in the same process could be given the very task it
// is busy with, and nobody outside would learn that the process has to go.
func TestALostWorkerDoesNotComeBackWhileItsHandlerRuns(t *testing.T) {
	started, release := make(chan struct{}, 10), make(chan struct{})
	defer close(release)
	d := newDrained(t, func(context.Context, *sdk.TaskContext) (any, error) {
		started <- struct{}{}
		<-release
		return nil, errors.New("too late")
	}, 0)
	defer d.sigterm()
	<-started
	if _, err := d.db.Conn().Exec(d.ctx, `UPDATE workers SET status = 'LOST'`); err != nil {
		t.Fatal(err)
	}
	err := d.returned(drainTiming.LeaseDuration + 5*time.Second)
	if !errors.Is(err, worker.ErrStillExecuting) || !errors.Is(err, engine.ErrWorkerLost) {
		t.Errorf("Serve returned %v, want ErrStillExecuting and ErrWorkerLost", err)
	}
	workers, err := d.eng.ListWorkers(d.ctx)
	if err != nil || len(workers) != 1 {
		t.Errorf("%d workers were registered (%v), want 1", len(workers), err)
	}
}
