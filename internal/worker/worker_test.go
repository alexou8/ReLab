package worker_test

import (
	"context"
	"errors"
	"log/slog"
	"slices"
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
	ctx, stop := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(stop)
	quiet := slog.New(slog.DiscardHandler)
	d := &drained{t: t, ctx: ctx, db: testsupport.DB(t), served: make(chan error, 1)}
	var err error
	if d.eng, err = engine.New(d.db, engine.Options{Timing: drainTiming, Logger: quiet}); err != nil {
		t.Fatal(err)
	}
	reg := sdk.NewRegistry()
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
	serving, sigterm := context.WithCancel(ctx)
	d.sigterm = sigterm
	go func() { _ = engine.NewCoordinator(d.eng, quiet).Run(ctx) }()
	go func() {
		d.served <- worker.Serve(serving, d.eng, reg, worker.Options{
			Concurrency: 1, PollInterval: 20 * time.Millisecond, DrainTimeout: limit, Logger: quiet,
		})
	}()
	return d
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
	hold, held := make(chan struct{}), make(chan struct{})
	d := newDrained(t, func(context.Context, *sdk.TaskContext) (any, error) {
		deliveries.Add(1)
		return "done", nil
	}, 0)
	// The worker may have been quicker. Then there is no claim to interrupt, and
	// the rest holds all the same.
	go func() {
		_ = d.db.InTx(d.ctx, func(ctx context.Context, tx store.Conn) error {
			_, err := tx.Exec(ctx, `SELECT 1 FROM runs WHERE id = $1 FOR UPDATE`, d.run.ID)
			close(held)
			<-hold
			return err
		})
	}()
	<-held
	time.Sleep(100 * time.Millisecond)
	d.sigterm()
	time.Sleep(100 * time.Millisecond)
	close(hold)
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
