package engine_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/engine"
	"github.com/alexou8/relab/internal/event"
	"github.com/alexou8/relab/internal/fault"
	"github.com/alexou8/relab/internal/faultengine"
	"github.com/alexou8/relab/internal/idem"
	"github.com/alexou8/relab/internal/store"
	"github.com/alexou8/relab/sdk"
)

// TestASlowMeasurementCannotCauseTheDuplicateItMeasures holds a lock on the row
// that records an effect's outcome for longer than the task may take. The
// ledger has to be written regardless: an effect that has happened and is not
// in the ledger is repeated by the next attempt.
func TestASlowMeasurementCannotCauseTheDuplicateItMeasures(t *testing.T) {
	const yaml = `
name: slow-measurement
version: 1
steps:
  - name: pay
    handler: pay
    timeout: 1s
    retry: {max_attempts: 3, initial_delay: 10ms, multiplier: 1, max_delay: 10ms, jitter: 0}
`
	var db *store.DB
	var performed atomic.Int32
	locked, release := make(chan struct{}), make(chan struct{})
	f := newFixture(t, yaml, map[string]sdk.Handler{
		"pay": func(ctx context.Context, tc *sdk.TaskContext) (any, error) {
			return tc.Do(ctx, "charge", func(ctx context.Context) (any, error) {
				if performed.Add(1) > 1 {
					return "again", nil
				}
				go func() {
					// Outlives the attempt, which is the point of it.
					_ = db.InTx(context.WithoutCancel(ctx), func(ctx context.Context, tx store.Conn) error {
						_, err := tx.Exec(ctx, `SELECT 1 FROM effect_executions WHERE run_id = $1 FOR UPDATE`, tc.RunID)
						close(locked)
						<-release
						return err
					})
				}()
				<-locked
				return "charged", nil
			})
		},
	})
	db = f.db
	run := f.start(engine.CreateRunOptions{})
	go func() {
		defer close(release)
		select {
		case <-locked:
		case <-time.After(10 * time.Second):
			return
		}
		// Longer than the task's timeout, shorter than the measurement's.
		time.Sleep(2 * time.Second)
		if n, err := idem.New(db).CountForRun(context.Background(), run.ID); err != nil || n != 1 {
			t.Errorf("the ledger holds %d effects (%v) while the measurement is blocked, want 1", n, err)
		}
	}()
	if final := f.drive(run); final.Status != engine.RunSucceeded {
		t.Errorf("run ended %s", final.Status)
	}
	if n := performed.Load(); n != 1 {
		t.Errorf("the effect ran %d times", n)
	}
	var status string
	if err := f.db.Conn().QueryRow(f.ctx,
		`SELECT status FROM effect_executions WHERE run_id = $1`, run.ID).Scan(&status); err != nil || status != "PERFORMED" {
		t.Errorf("the measurement was left %q (%v); it is waited for before the task is acknowledged", status, err)
	}
}

// TestAWorkerThatIsGoneHoldsNothing covers both ways of being gone. The
// heartbeat already refused such a worker; claiming and renewing did not, so it
// kept taking tasks nobody would ever recover from it.
func TestAWorkerThatIsGoneHoldsNothing(t *testing.T) {
	leave := map[string]func(*fixture, uuid.UUID){
		"LOST": func(f *fixture, id uuid.UUID) {
			waitFor(f.t, 10*time.Second, func() bool {
				if _, err := f.eng.Reap(f.ctx); err != nil {
					f.t.Fatal(err)
				}
				return workerStatus(f.t, f, id) == engine.WorkerLost
			})
		},
		"STOPPED": func(f *fixture, id uuid.UUID) {
			if err := f.eng.RetireWorker(f.ctx, id); err != nil {
				f.t.Fatal(err)
			}
		},
	}
	for name, leave := range leave {
		t.Run(name, func(t *testing.T) {
			timing := fastTiming()
			timing.LeaseDuration, timing.LeaseRenewInterval = time.Minute, 10*time.Second
			f := newTimedFixture(t, linearYAML, map[string]sdk.Handler{"ok": okHandler}, timing)
			run := f.start(engine.CreateRunOptions{})
			gone := mustRegisterWorker(t, f.eng, "gone")
			claimed, err := f.eng.ClaimTasksForRun(f.ctx, gone, run.ID, 1)
			if err != nil || len(claimed) != 1 {
				t.Fatalf("claimed %d tasks: %v", len(claimed), err)
			}
			leave(f, gone)

			renewed, _, err := f.eng.RenewLease(f.ctx, gone, []engine.Lease{claimed[0].Lease()})
			if !errors.Is(err, engine.ErrWorkerLost) || len(renewed) != 0 {
				t.Errorf("it renewed %v (%v), want ErrWorkerLost", renewed, err)
			}
			// Its lease has been released; the sweep makes the task claimable.
			waitFor(t, 5*time.Second, func() bool {
				if _, err := f.eng.Reap(f.ctx); err != nil {
					t.Fatal(err)
				}
				tasks, err := f.eng.Tasks(f.ctx, run.ID)
				if err != nil {
					t.Fatal(err)
				}
				for _, task := range tasks {
					if task.Name == "first" {
						return task.Status == engine.TaskReady
					}
				}
				return false
			})
			again, err := f.eng.ClaimTasksForRun(f.ctx, gone, run.ID, 1)
			if !errors.Is(err, engine.ErrWorkerLost) || len(again) != 0 {
				t.Errorf("it claimed %d tasks (%v), want ErrWorkerLost", len(again), err)
			}
		})
	}
}

// TestAnInProcessRunKeepsItsLease runs a handler for longer than its lease
// beside a control plane, which is `relab run` on a machine that also runs
// `relab server`. The in-process worker used to neither heartbeat nor renew, so
// the sweep took its task away while it was working on it.
func TestAnInProcessRunKeepsItsLease(t *testing.T) {
	var calls atomic.Int32
	// Long enough that a machine too busy to run the worker for a second does not
	// cost it the lease, which would be right and is not what is asked here.
	timing := fastTiming()
	timing.LeaseDuration, timing.LeaseRenewInterval = 2*time.Second, 200*time.Millisecond
	timing.LostAfterBeats = 20
	f := newTimedFixture(t, linearYAML, map[string]sdk.Handler{
		"ok": func(ctx context.Context, tc *sdk.TaskContext) (any, error) {
			calls.Add(1)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(3 * timing.LeaseDuration / 2):
				return "done", nil
			}
		},
	}, timing)
	ctx, stop := context.WithCancel(f.ctx)
	swept := make(chan struct{})
	go func() {
		defer close(swept)
		_ = engine.NewCoordinator(f.eng, discardLogger()).Run(ctx)
	}()
	defer func() { stop(); <-swept }()

	run := f.drive(f.start(engine.CreateRunOptions{}))
	if run.Status != engine.RunSucceeded || calls.Load() != 2 {
		t.Errorf("run ended %s after %d handler calls, want SUCCEEDED after 2", run.Status, calls.Load())
	}
	for _, kind := range f.types(run.ID) {
		if kind == event.TaskLeaseExpired || kind == event.WorkerLost {
			t.Errorf("the journal has %s for a worker that never stopped working", kind)
		}
	}
}

// TestAnInProcessRunStopsWhenItsWorkerIsWrittenOff: its task belongs to someone
// else from that moment on.
func TestAnInProcessRunStopsWhenItsWorkerIsWrittenOff(t *testing.T) {
	var f *fixture
	f = newTimedFixture(t, linearYAML, map[string]sdk.Handler{
		"ok": func(ctx context.Context, tc *sdk.TaskContext) (any, error) {
			if err := f.eng.RetireWorker(ctx, f.runs.WorkerID()); err != nil {
				return nil, err
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(5 * time.Second):
				t.Error("the handler was left running")
				return nil, nil
			}
		},
	}, fastTiming())
	run := f.start(engine.CreateRunOptions{})
	if _, err := f.runs.Run(f.ctx, run.ID); !errors.Is(err, engine.ErrWorkerLost) {
		t.Errorf("Run returned %v, want ErrWorkerLost", err)
	}
}

// TestADeliveryAfterTheRecordIsNotCutShort: once a task is recorded there is no
// lease left to renew, which is not the same as having lost it. The second
// delivery a scenario asked for was cancelled by the next renewal.
func TestADeliveryAfterTheRecordIsNotCutShort(t *testing.T) {
	timing := fastTiming()
	var finished, cut atomic.Int32
	f := newTimedFixture(t, linearYAML, map[string]sdk.Handler{
		"ok": func(ctx context.Context, tc *sdk.TaskContext) (any, error) {
			select {
			case <-ctx.Done():
				cut.Add(1)
				return nil, ctx.Err()
			case <-time.After(3 * timing.LeaseRenewInterval):
				finished.Add(1)
				return "done", nil
			}
		},
	}, timing)
	scenario, err := fault.Build(fault.Scenario{Name: "late-duplicate", Seed: 1, Faults: []fault.Fault{{
		Type: fault.DuplicateDelivery, At: fault.AfterTaskFinish, Target: fault.Target{Task: "first", Attempt: 1},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	run := f.start(engine.CreateRunOptions{ScenarioName: scenario.Name, ScenarioHash: scenario.Hash})
	if err := f.eng.DriveWithFaults(f.ctx, run.ID, f.reg,
		faultengine.NewSource(f.eng, faultengine.StaticLookup(scenario))); err != nil {
		t.Fatal(err)
	}
	if finished.Load() != 3 || cut.Load() != 0 {
		t.Errorf("%d deliveries finished and %d were cut short, want 3 and 0", finished.Load(), cut.Load())
	}
}
