package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/engine"
	"github.com/alexou8/relab/internal/event"
	"github.com/alexou8/relab/internal/fault"
	"github.com/alexou8/relab/internal/faultengine"
	"github.com/alexou8/relab/internal/idem"
	"github.com/alexou8/relab/sdk"
)

// actions are what a worker does about an attempt it holds, each of which has
// to be refused once it does not. An effect is begun from inside a handler and
// answers with what the handler was told.
var actions = map[string]func(f *fixture, worker uuid.UUID, task engine.ClaimedTask) error{
	"start": func(f *fixture, worker uuid.UUID, task engine.ClaimedTask) error {
		return f.eng.StartTask(f.ctx, worker, task.Task, task.Handler)
	},
	"succeed": func(f *fixture, worker uuid.UUID, task engine.ClaimedTask) error {
		return f.eng.CompleteTask(f.ctx, worker, task.Task, engine.Outcome{})
	},
	"fail": func(f *fixture, worker uuid.UUID, task engine.ClaimedTask) error {
		return f.eng.CompleteTask(f.ctx, worker, task.Task, engine.Outcome{Err: errors.New("no")})
	},
	"renew": func(f *fixture, worker uuid.UUID, task engine.ClaimedTask) error {
		renewed, _, err := f.eng.RenewLease(f.ctx, worker, []engine.Lease{task.Lease()})
		if err == nil && len(renewed) == 0 {
			err = engine.ErrLeaseLost
		}
		return err
	},
	"protected effect":   beginEffect((*sdk.TaskContext).Do),
	"unprotected effect": beginEffect((*sdk.TaskContext).DoUnprotected),
}

type doFunc = func(*sdk.TaskContext, context.Context, string, func(context.Context) (any, error)) (json.RawMessage, error)

func beginEffect(do doFunc) func(*fixture, uuid.UUID, engine.ClaimedTask) error {
	return func(f *fixture, _ uuid.UUID, _ engine.ClaimedTask) error {
		got := make(chan error, 1)
		f.inHandler <- func(ctx context.Context, tc *sdk.TaskContext) {
			_, err := do(tc, ctx, "charge", func(context.Context) (any, error) {
				f.performed.Add(1)
				return "charged", nil
			})
			got <- err
		}
		return <-got
	}
}

// inFlight starts a run whose first task is claimed and, unless the action is to
// start it, started. For an effect that means a handler waiting to be told what
// to do; stop lets it go.
func inFlight(t *testing.T, action string) (f *fixture, worker uuid.UUID, task engine.ClaimedTask, stop func()) {
	t.Helper()
	inHandler, entered := make(chan func(context.Context, *sdk.TaskContext)), make(chan struct{})
	f = newTimedFixture(t, linearYAML, map[string]sdk.Handler{
		"ok": func(ctx context.Context, tc *sdk.TaskContext) (any, error) {
			close(entered)
			for do := range inHandler {
				do(ctx, tc)
			}
			return "done", nil
		},
	}, slowTiming())
	f.inHandler = inHandler
	run := f.start(engine.CreateRunOptions{})
	worker = mustRegisterWorker(t, f.eng, "holder")
	task = f.claimOne(worker, run)
	switch action {
	case "start":
	case "protected effect", "unprotected effect":
		x := engine.NewExecutor(f.eng, f.reg, worker, discardLogger())
		executed := make(chan struct{})
		go func() { defer close(executed); _ = x.Execute(f.ctx, task) }()
		<-entered
		return f, worker, task, func() { close(inHandler); <-executed }
	default:
		if err := f.eng.StartTask(f.ctx, worker, task.Task, task.Handler); err != nil {
			t.Fatal(err)
		}
	}
	return f, worker, task, func() {}
}

// TestAWaitForALockDoesNotReviveALease lets a lease run out while the transaction
// that depends on it is waiting for a lock. The time used to be taken before the
// wait, by which the lease was still good.
func TestAWaitForALockDoesNotReviveALease(t *testing.T) {
	for name, act := range actions {
		t.Run(name, func(t *testing.T) {
			f, worker, task, stop := inFlight(t, name)
			before := f.types(task.RunID)
			holder := f.begin()
			holder.exec(`SELECT 1 FROM runs WHERE id = $1 FOR UPDATE`, task.RunID)
			f.exec(`UPDATE tasks SET lease_expires_at = clock_timestamp() + interval '1 second' WHERE id = $1`, task.Task.ID)
			answer := make(chan error, 1)
			go func() { answer <- act(f, worker, task) }()
			holder.waitUntilBlocking(1)
			holder.exec(`SELECT pg_sleep_until(lease_expires_at + interval '10 milliseconds') FROM tasks WHERE id = $1`, task.Task.ID)
			holder.commit()
			if err := <-answer; !errors.Is(err, engine.ErrLeaseLost) {
				t.Errorf("got %v, want ErrLeaseLost: the lease ran out during the wait", err)
			}
			if after := f.types(task.RunID); !slices.Equal(before, after) {
				t.Errorf("the journal went on: %v", after[len(before):])
			}
			if n := f.performed.Load(); n != 0 {
				t.Errorf("the effect was performed %d times", n)
			}
			stop()
		})
	}
}

// TestCancellingARunMeetsWhateverItsWorkerIsDoing stops a cancellation half-way,
// with the run locked and its tasks yet to come, and has the worker act then. A
// worker that takes its task before the run closes the circle, and PostgreSQL
// ends one of the two with a deadlock.
func TestCancellingARunMeetsWhateverItsWorkerIsDoing(t *testing.T) {
	for name, act := range actions {
		t.Run(name, func(t *testing.T) {
			f, worker, task, stop := inFlight(t, name)
			meetCancellation(f, task.RunID, func() error { return act(f, worker, task) }, engine.ErrLeaseLost)
			if n := f.performed.Load(); n != 0 {
				t.Errorf("the effect was performed %d times in a cancelled run", n)
			}
			stop()
		})
	}
	t.Run("sweep", func(t *testing.T) {
		f, _, task, _ := inFlight(t, "sweep")
		f.exec(`UPDATE tasks SET lease_expires_at = now() - interval '1 second' WHERE id = $1`, task.Task.ID)
		meetCancellation(f, task.RunID, func() error { _, err := f.eng.Reap(f.ctx); return err }, nil)
	})
	t.Run("repeated effect", func(t *testing.T) {
		f, worker, task, stop := inFlight(t, "protected effect")
		effect := actions["protected effect"]
		if err := effect(f, worker, task); err != nil {
			t.Fatal(err)
		}
		meetCancellation(f, task.RunID, func() error { return effect(f, worker, task) }, engine.ErrLeaseLost)
		if n := f.performed.Load(); n != 1 {
			t.Errorf("the effect was performed %d times", n)
		}
		stop()
	})
}

func meetCancellation(f *fixture, runID uuid.UUID, act func() error, want error) {
	f.t.Helper()
	// The cancellation takes the run, then the tasks that have not started. The
	// one held here is not the worker's.
	holder := f.begin()
	holder.exec(`SELECT 1 FROM tasks WHERE run_id = $1 AND task_name = 'second' FOR UPDATE`, runID)
	cancelled, acted := make(chan error, 1), make(chan error, 1)
	go func() { cancelled <- f.eng.CancelRun(f.ctx, runID, "test") }()
	holder.waitUntilBlocking(1)
	go func() { acted <- act() }()
	holder.waitUntilBlocking(2)
	holder.commit()
	if err := <-cancelled; err != nil {
		f.t.Errorf("the cancellation failed: %v", err)
	}
	if err := <-acted; !errors.Is(err, want) {
		f.t.Errorf("the worker got %v, want %v", err, want)
	}
	if types := f.types(runID); types[len(types)-1] != event.RunCancelled {
		f.t.Errorf("the journal ends with %s", types[len(types)-1])
	}
}

// TestASuccessIsDatedAfterItsWait: whether a task made a deadline is read off its
// TASK_SUCCEEDED, which used to carry the time its worker began to ask.
func TestASuccessIsDatedAfterItsWait(t *testing.T) {
	f := newTimedFixture(t, linearYAML, map[string]sdk.Handler{"ok": okHandler}, slowTiming())
	clock := newTestClock(time.Now())
	eng, err := engine.New(f.db, engine.Options{Timing: slowTiming(), Logger: discardLogger(), Clock: clock.now})
	if err != nil {
		t.Fatal(err)
	}
	run := f.start(engine.CreateRunOptions{})
	worker := mustRegisterWorker(t, f.eng, "late")
	task := f.claimOne(worker, run)
	if err := eng.StartTask(f.ctx, worker, task.Task, task.Handler); err != nil {
		t.Fatal(err)
	}
	holder := f.begin()
	holder.exec(`SELECT 1 FROM runs WHERE id = $1 FOR UPDATE`, run.ID)
	completed := make(chan error, 1)
	go func() { completed <- eng.CompleteTask(f.ctx, worker, task.Task, engine.Outcome{}) }()
	holder.waitUntilBlocking(1)
	deadline := clock.now().Add(time.Second)
	clock.advance(time.Minute)
	holder.commit()
	if err := <-completed; err != nil {
		t.Fatal(err)
	}
	events, err := f.eng.Events(f.ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if e.Type == event.TaskSucceeded && !e.OccurredAt.After(deadline) {
			t.Errorf("the task succeeded a minute late and is dated %s before the deadline", deadline.Sub(e.OccurredAt))
		}
	}
}

// TestADeliveryAfterTheRecordHasNoSayInAnEndedRun delivers a task again after its
// record, when there is no lease to ask about, and takes away the run or the
// worker in the middle of it.
func TestADeliveryAfterTheRecordHasNoSayInAnEndedRun(t *testing.T) {
	ends := map[string]func(f *fixture, run engine.Run, worker uuid.UUID){
		"run cancelled": revocations["run cancelled"],
		"worker lost":   revocations["worker lost"],
	}
	for how, end := range ends {
		for what, do := range map[string]doFunc{
			"protected": (*sdk.TaskContext).Do, "unprotected": (*sdk.TaskContext).DoUnprotected,
		} {
			t.Run(what+" after "+how, func(t *testing.T) {
				var f *fixture
				var x *engine.Executor
				var run engine.Run
				var worker uuid.UUID
				deliveries, performed := 0, 0
				f = newTimedFixture(t, linearYAML, map[string]sdk.Handler{
					"ok": func(ctx context.Context, tc *sdk.TaskContext) (any, error) {
						if deliveries++; deliveries == 1 {
							return "done", nil
						}
						end(f, run, worker)
						_, err := do(tc, context.WithoutCancel(ctx), "charge", func(context.Context) (any, error) {
							performed++
							return "charged", nil
						})
						if !errors.Is(err, engine.ErrLeaseLost) {
							t.Errorf("the effect was answered with %v, want ErrLeaseLost", err)
						}
						if how == "run cancelled" {
							if err := x.Renew(context.WithoutCancel(ctx)); err != nil {
								t.Error(err)
							}
							if ctx.Err() == nil {
								t.Error("the delivery goes on in a run that was cancelled")
							}
						}
						return nil, err
					},
				}, slowTiming())
				worker = mustRegisterWorker(t, f.eng, "again")
				run = f.start(engine.CreateRunOptions{})
				points := &hooks{}
				points.point = func(point string, _ int) {
					if point == "after-task-finish" {
						points.duplicates = 1
					}
				}
				x = engine.NewExecutor(f.eng, f.reg, worker, discardLogger()).WithFaults(points)
				if err := x.Execute(f.ctx, f.claimOne(worker, run)); err != nil {
					t.Fatal(err)
				}
				if deliveries != 2 || performed != 0 {
					t.Errorf("%d deliveries performed %d effects, want 2 and 0", deliveries, performed)
				}
			})
		}
	}
}

// TestNoFaultStrikesAnAttemptThatWasRevoked: the attempt has had its effect and
// lost its lease meanwhile. A crash would be shown in the journal as the fault
// of an attempt that is no longer the task's, and would end a process that is
// busy with others. The effect itself is recorded; it has happened.
func TestNoFaultStrikesAnAttemptThatWasRevoked(t *testing.T) {
	// A crash that did strike would end the test's own process, which is one way
	// of failing.
	faults := map[string]fault.Fault{
		"before the record": {Type: fault.WorkerCrash, At: fault.AfterEffect},
		"after the record":  {Type: fault.HTTPError, At: fault.AfterEffect},
		"before the ack":    {Type: fault.DuplicateDelivery, At: fault.BeforeTaskAck},
	}
	for where, rule := range faults {
		for how, revoke := range revocations {
			t.Run(where+", "+how, func(t *testing.T) {
				rule.Target = fault.Target{Task: "first", Attempt: 1}
				scenario, err := fault.Build(fault.Scenario{Name: "strike", Seed: 1, Faults: []fault.Fault{rule}})
				if err != nil {
					t.Fatal(err)
				}
				var f *fixture
				var run engine.Run
				var worker uuid.UUID
				deliveries := 0
				f = newTimedFixture(t, linearYAML, map[string]sdk.Handler{
					"ok": func(ctx context.Context, tc *sdk.TaskContext) (any, error) {
						deliveries++
						return tc.Do(ctx, "charge", func(context.Context) (any, error) {
							revoke(f, run, worker)
							return "charged", nil
						})
					},
				}, slowTiming())
				worker = mustRegisterWorker(t, f.eng, "struck")
				run = f.start(engine.CreateRunOptions{
					ScenarioName: scenario.Name, ScenarioHash: scenario.Hash,
				})
				source := faultengine.NewSource(f.eng, faultengine.StaticLookup(scenario))
				x := engine.NewExecutor(f.eng, f.reg, worker, discardLogger()).WithFaults(source)
				if err := x.Execute(f.ctx, f.claimOne(worker, run)); !errors.Is(err, engine.ErrLeaseLost) {
					t.Errorf("Execute returned %v, want ErrLeaseLost", err)
				}
				if n := source.Injector(run.ID).Fired(); n != 0 || slices.Contains(f.types(run.ID), event.FaultInjected) {
					t.Errorf("%d faults took effect; the journal is %v", n, f.types(run.ID))
				}
				if n, err := idem.New(f.db).CountForRun(f.ctx, run.ID); err != nil || n != 1 || deliveries != 1 {
					t.Errorf("%d effects recorded in %d deliveries (%v), want 1 and 1", n, deliveries, err)
				}
			})
		}
	}
}

// TestAClaimStepsOverABusyRun: a run is locked for every step it takes, so a
// claim that waited for the oldest one would line a whole pool up behind it. When
// there is no other run, waiting is right: the tasks are there.
func TestAClaimStepsOverABusyRun(t *testing.T) {
	f := newTimedFixture(t, linearYAML, map[string]sdk.Handler{"ok": okHandler}, slowTiming())
	worker := mustRegisterWorker(t, f.eng, "claimer")
	oldest, next := f.start(engine.CreateRunOptions{}), f.start(engine.CreateRunOptions{})
	holder := f.begin()
	holder.exec(`SELECT 1 FROM runs WHERE id = $1 FOR UPDATE`, oldest.ID)

	claimed, err := f.eng.ClaimTasks(f.ctx, worker, 1)
	if err != nil || len(claimed) != 1 || claimed[0].RunID != next.ID {
		t.Fatalf("claimed %v (%v), want the task of the run nobody holds", claimed, err)
	}
	type answer struct {
		tasks []engine.ClaimedTask
		err   error
	}
	waited := make(chan answer, 1)
	go func() {
		tasks, err := f.eng.ClaimTasks(f.ctx, worker, 1)
		waited <- answer{tasks, err}
	}()
	holder.waitUntilBlocking(1)
	holder.commit()
	if got := <-waited; got.err != nil || len(got.tasks) != 1 || got.tasks[0].RunID != oldest.ID {
		t.Errorf("claimed %v (%v), want the task of the run that was busy", got.tasks, got.err)
	}
}
