package engine_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/config"
	"github.com/alexou8/relab/internal/engine"
	"github.com/alexou8/relab/internal/event"
	"github.com/alexou8/relab/internal/store"
	"github.com/alexou8/relab/internal/testsupport"
	"github.com/alexou8/relab/sdk"
)

// The tests here keep one run locked, as a transaction does that is slow or whose
// process has been suspended, and ask what becomes of everything else.

// soon is ample for anything that does not have to wait, and far less than the
// locks here are held for.
const soon = 3 * time.Second

// within fails a test whose act is still waiting when it should long be done.
func within[T any](t *testing.T, limit time.Duration, what string, act func() (T, error)) T {
	t.Helper()
	type answer struct {
		value T
		err   error
	}
	done := make(chan answer, 1)
	go func() {
		value, err := act()
		done <- answer{value, err}
	}()
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("%s: %v", what, got.err)
		}
		return got.value
	case <-time.After(limit):
		t.Fatalf("%s: still waiting after %s", what, limit)
	}
	panic("unreachable")
}

// poolOf returns a second engine on the test's database, with a pool of its own.
func (f *fixture) poolOf(conns int32, timing config.Timing) (*store.DB, *engine.Engine) {
	f.t.Helper()
	cfg := store.DefaultConfig(testsupport.DatabaseDSN(f.t, f.db))
	cfg.MaxConns = conns
	db, err := store.Open(f.ctx, cfg)
	if err != nil {
		f.t.Fatal(err)
	}
	eng, err := engine.New(db, engine.Options{Timing: timing, Logger: discardLogger()})
	if err != nil {
		f.t.Fatal(err)
	}
	return db, eng
}

// hold locks a run until the test lets go of it.
func (f *fixture) hold(run uuid.UUID) *session {
	f.t.Helper()
	holder := f.begin()
	holder.exec(`SELECT 1 FROM runs WHERE id = $1 FOR NO KEY UPDATE`, run)
	return holder
}

func (f *fixture) taskOf(run uuid.UUID) engine.Task {
	f.t.Helper()
	tasks, err := f.eng.Tasks(f.ctx, run)
	if err != nil {
		f.t.Fatal(err)
	}
	return tasks[0]
}

const oneStepYAML = `
name: one-step
version: 1
steps:
  - {name: only, handler: ok, retry: {max_attempts: 3, initial_delay: 1ms, multiplier: 1, max_delay: 1ms, jitter: 0}}
`

// TestNoTransactionNeedsASecondConnection runs every step of a task's life on a
// pool of one. A transaction that asks the pool for another connection waits
// there for its own, which PostgreSQL cannot see and will not break. A larger
// pool only takes more of them at once.
func TestNoTransactionNeedsASecondConnection(t *testing.T) {
	f := newTimedFixture(t, linearYAML, map[string]sdk.Handler{
		"ok": func(ctx context.Context, tc *sdk.TaskContext) (any, error) {
			return tc.Do(ctx, "charge", func(context.Context) (any, error) { return "charged", nil })
		},
	}, slowTiming())
	db, eng := f.poolOf(1, slowTiming())
	// Not in a Cleanup: closing a pool waits for the connection of a transaction
	// that is stuck.
	run := f.start(engine.CreateRunOptions{})
	worker := mustRegisterWorker(t, eng, "narrow")
	done := struct{}{}
	step := func(what string, act func(ctx context.Context) error) {
		t.Helper()
		within(t, 2*soon, what, func() (struct{}, error) {
			ctx, cancel := context.WithTimeout(f.ctx, soon)
			defer cancel()
			return done, act(ctx)
		})
	}
	var task engine.ClaimedTask
	claim := func(ctx context.Context) error {
		claimed, err := eng.ClaimTasksForRun(ctx, worker, run.ID, 1)
		if err == nil && len(claimed) != 1 {
			err = errors.New("nothing was claimed")
		}
		if err == nil {
			task = claimed[0]
		}
		return err
	}
	start := func(ctx context.Context) error { return eng.StartTask(ctx, worker, task.Task, task.Handler) }
	expire := func() {
		f.exec(`UPDATE tasks SET lease_expires_at = now() - interval '1 second' WHERE id = $1`, task.Task.ID)
	}
	reap := func(ctx context.Context) error { _, err := eng.Reap(ctx); return err }

	step("claim", claim)
	step("start", start)
	step("renew", func(ctx context.Context) error {
		_, _, err := eng.RenewLease(ctx, worker, []engine.Lease{task.Lease()})
		return err
	})
	step("complete", func(ctx context.Context) error {
		return eng.CompleteTask(ctx, worker, task.Task, engine.Outcome{})
	})
	step("claim the next", claim)
	expire()
	step("requeue what expired", reap)
	step("claim it again", claim)
	step("execute", func(ctx context.Context) error {
		return engine.NewExecutor(eng, f.reg, worker, discardLogger()).Execute(ctx, task)
	})
	if final, err := f.eng.RunByID(f.ctx, run.ID); err != nil || final.Status != engine.RunSucceeded {
		t.Errorf("the run is %s (%v), want SUCCEEDED", final.Status, err)
	}

	run = f.start(engine.CreateRunOptions{})
	step("claim the last attempt", claim)
	f.exec(`UPDATE tasks SET attempt = 100 WHERE id = $1`, task.Task.ID)
	expire()
	step("dead-letter what expired", reap)
	step("cancel", func(ctx context.Context) error {
		other := f.start(engine.CreateRunOptions{})
		return eng.CancelRun(ctx, other.ID, "test")
	})
	step("retire", func(ctx context.Context) error { return eng.RetireWorker(ctx, worker) })
	db.Close()
}

// TestABusyRunCostsOnlyItsOwnLeases renews, on the usual interval, the leases a
// worker holds in several runs of which one is locked for longer than a lease
// lasts. The renewals used to be made one after the other, each waiting for as
// long as it took.
func TestABusyRunCostsOnlyItsOwnLeases(t *testing.T) {
	timing := fastTiming()
	timing.LeaseDuration = time.Second
	release := make(chan struct{})
	f := newTimedFixture(t, oneStepYAML, map[string]sdk.Handler{
		"ok": func(ctx context.Context, _ *sdk.TaskContext) (any, error) {
			select {
			case <-release:
				return "done", nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}, timing)
	worker := mustRegisterWorker(t, f.eng, "shared")
	x := engine.NewExecutor(f.eng, f.reg, worker, discardLogger())
	executed := make(chan error, 4)
	runs := make([]uuid.UUID, 4)
	for i := range runs {
		runs[i] = f.start(engine.CreateRunOptions{}).ID
		task := f.claimOne(worker, engine.Run{ID: runs[i]})
		go func() { executed <- x.Execute(f.ctx, task) }()
	}
	waitFor(t, 5*time.Second, func() bool {
		return !slices.ContainsFunc(runs, func(id uuid.UUID) bool { return f.taskOf(id).Status != engine.TaskRunning })
	})

	holder := f.hold(runs[0])
	ctx, stop := context.WithCancel(f.ctx)
	defer stop()
	go func() {
		for ctx.Err() == nil {
			_ = x.Renew(ctx)
			time.Sleep(timing.LeaseRenewInterval)
		}
	}()
	for until := time.Now().Add(2 * timing.LeaseDuration); time.Now().Before(until); time.Sleep(20 * time.Millisecond) {
		for _, id := range runs[1:] {
			if task := f.taskOf(id); task.LeaseExpiresAt == nil || time.Until(*task.LeaseExpiresAt) <= 0 {
				t.Fatalf("a lease ran out in a run nobody was keeping: %s", task.Status)
			}
		}
		// Not being able to renew is not the same as having lost the lease.
		if n := x.Active(); n != len(runs) {
			t.Fatalf("%d tasks are being executed, want %d", n, len(runs))
		}
	}
	holder.commit()
	close(release)
	succeeded := 0
	for range runs {
		if err := <-executed; err == nil {
			succeeded++
		}
	}
	if succeeded < len(runs)-1 {
		t.Errorf("%d of %d tasks were recorded, want all but the one whose run was locked", succeeded, len(runs))
	}
}

// TestAWaitingWorkerStillReportsItself has a worker's completion wait for a busy
// run. The worker's own row was locked for as long, and a worker that cannot
// report itself is written off.
func TestAWaitingWorkerStillReportsItself(t *testing.T) {
	f := newTimedFixture(t, oneStepYAML, map[string]sdk.Handler{"ok": okHandler}, slowTiming())
	run := f.start(engine.CreateRunOptions{})
	worker := mustRegisterWorker(t, f.eng, "waiting")
	task := f.claimOne(worker, run)
	if err := f.eng.StartTask(f.ctx, worker, task.Task, task.Handler); err != nil {
		t.Fatal(err)
	}
	holder := f.hold(run.ID)
	completed := make(chan error, 1)
	go func() { completed <- f.eng.CompleteTask(f.ctx, worker, task.Task, engine.Outcome{}) }()
	holder.waitUntilBlocking(1)
	within(t, soon, "heartbeat", func() (any, error) { return nil, f.eng.Heartbeat(f.ctx, worker, 1) })
	holder.commit()
	if err := <-completed; err != nil {
		t.Errorf("the completion got %v", err)
	}
}

// TestACompletionGivesUpOnceItsLeaseIsGone: a worker executes only so many tasks at
// a time, and one that goes on waiting to store an outcome that will be refused
// takes a place from the other runs for as long as its own is locked.
func TestACompletionGivesUpOnceItsLeaseIsGone(t *testing.T) {
	f := newTimedFixture(t, oneStepYAML, map[string]sdk.Handler{"ok": okHandler}, slowTiming())
	run := f.start(engine.CreateRunOptions{})
	worker := mustRegisterWorker(t, f.eng, "waiting")
	task := f.claimOne(worker, run)
	if err := f.eng.StartTask(f.ctx, worker, task.Task, task.Handler); err != nil {
		t.Fatal(err)
	}
	holder := f.hold(run.ID)
	completed := make(chan error, 1)
	go func() { completed <- f.eng.CompleteTask(f.ctx, worker, task.Task, engine.Outcome{}) }()
	holder.waitUntilBlocking(1)
	f.exec(`UPDATE tasks SET lease_expires_at = now() - interval '1 second' WHERE run_id = $1`, run.ID)
	err := within(t, soon, "completion", func() (error, error) { return <-completed, nil })
	if !errors.Is(err, engine.ErrLeaseLost) {
		t.Errorf("the completion got %v, want ErrLeaseLost", err)
	}
	holder.commit()
}

// TestCompletionsWaitingForOneRunLeaveThePoolToOthers has more completions waiting
// for a run than the process has connections. If each kept its own, nothing else
// in the process would run until the lock was free.
func TestCompletionsWaitingForOneRunLeaveThePoolToOthers(t *testing.T) {
	const yaml = `
name: wide
version: 1
steps:
  - {name: a, handler: ok}
  - {name: b, handler: ok}
  - {name: c, handler: ok}
`
	f := newTimedFixture(t, yaml, map[string]sdk.Handler{"ok": okHandler}, slowTiming())
	run := f.start(engine.CreateRunOptions{})
	worker := mustRegisterWorker(t, f.eng, "narrow")
	tasks, err := f.eng.ClaimTasksForRun(f.ctx, worker, run.ID, 3)
	if err != nil || len(tasks) != 3 {
		t.Fatalf("claimed %d (%v)", len(tasks), err)
	}
	_, eng := f.poolOf(2, slowTiming())
	holder := f.hold(run.ID)
	completed := make(chan error, len(tasks))
	for _, task := range tasks {
		go func() {
			completed <- eng.CompleteTask(f.ctx, worker, task.Task, engine.Outcome{Err: errors.New("no"), Permanent: true})
		}()
	}
	holder.waitUntilBlocking(2)
	for range 3 {
		within(t, soon, "heartbeat", func() (any, error) { return nil, eng.Heartbeat(f.ctx, worker, 3) })
	}
	holder.commit()
	for range tasks {
		if err := <-completed; err != nil && !errors.Is(err, engine.ErrLeaseLost) {
			t.Errorf("a completion got %v", err)
		}
	}
}

// TestASweepIsNotHeldUpByABusyRun has something for each part of the sweep to do
// in a run that is locked, and the same in one that is not. Every coordinator
// used to stop at the first and wait, and none got to the second.
func TestASweepIsNotHeldUpByABusyRun(t *testing.T) {
	timing := slowTiming()
	timing.LeaseDuration = 20 * time.Second // the sweep's patience is a part of it
	timing.LeaseRenewInterval = 5 * time.Second
	cases := map[string]struct {
		due  func(f *fixture, run uuid.UUID)
		done func(f *fixture, run uuid.UUID) bool
	}{
		"expired lease": {
			due: func(f *fixture, run uuid.UUID) {
				f.claimOne(mustRegisterWorker(f.t, f.eng, "gone"), engine.Run{ID: run})
				f.exec(`UPDATE tasks SET lease_expires_at = now() - interval '1 second' WHERE run_id = $1`, run)
			},
			done: func(f *fixture, run uuid.UUID) bool { return f.taskOf(run).Status == engine.TaskReady },
		},
		"lost worker": {
			due: func(f *fixture, run uuid.UUID) {
				worker := mustRegisterWorker(f.t, f.eng, "silent")
				f.claimOne(worker, engine.Run{ID: run})
				f.exec(`UPDATE workers SET last_heartbeat = now() - interval '1 hour' WHERE id = $1`, worker)
			},
			done: func(f *fixture, run uuid.UUID) bool { return slices.Contains(f.types(run), event.WorkerLost) },
		},
		"due retry": {
			due: func(f *fixture, run uuid.UUID) {
				f.exec(`UPDATE tasks SET status = 'RETRYING', scheduled_at = now() - interval '1 second' WHERE run_id = $1`, run)
			},
			done: func(f *fixture, run uuid.UUID) bool { return f.taskOf(run).Status == engine.TaskReady },
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newTimedFixture(t, oneStepYAML, map[string]sdk.Handler{"ok": okHandler}, timing)
			busy, free := f.start(engine.CreateRunOptions{}).ID, f.start(engine.CreateRunOptions{}).ID
			c.due(f, busy)
			c.due(f, free)
			holder := f.hold(busy)
			for range 2 {
				within(t, 2*soon, "sweep", func() (engine.ReapResult, error) { return f.eng.Reap(f.ctx) })
			}
			if !c.done(f, free) {
				t.Error("the run nobody was keeping was not seen to")
			}
			if c.done(f, busy) {
				t.Error("the locked run was changed")
			}
			holder.commit()
			if _, err := f.eng.Reap(f.ctx); err != nil {
				t.Fatal(err)
			}
			if !c.done(f, busy) {
				t.Error("the run that had been busy was not seen to afterwards")
			}
		})
	}
}

// TestAClaimLooksPastTheTasksOfABusyRun: the oldest tasks, as many as a claim
// looks at and more, all belong to one run that is locked.
func TestAClaimLooksPastTheTasksOfABusyRun(t *testing.T) {
	f := newTimedFixture(t, oneStepYAML, map[string]sdk.Handler{"ok": okHandler}, slowTiming())
	busy, next := f.start(engine.CreateRunOptions{}).ID, f.start(engine.CreateRunOptions{}).ID
	f.exec(`
		INSERT INTO tasks (id, run_id, task_name, attempt, max_attempts, status, scheduled_at,
		                   idempotency_key, created_at, updated_at)
		SELECT gen_random_uuid(), run_id, task_name || n, 0, max_attempts, 'READY',
		       scheduled_at - interval '1 minute', idempotency_key || n, created_at, updated_at
		FROM tasks, generate_series(1, 200) n WHERE run_id = $1`, busy)
	f.hold(busy)
	worker := mustRegisterWorker(t, f.eng, "claimer")
	claimed := within(t, soon, "claim", func() ([]engine.ClaimedTask, error) { return f.eng.ClaimTasks(f.ctx, worker, 1) })
	if len(claimed) != 1 || claimed[0].RunID != next {
		t.Errorf("claimed %v, want the task of the run nobody holds", claimed)
	}
}

// TestAClaimThatWaitsStillLooksAround: with nothing but a busy run to claim from,
// a claim waits for it. Work that turns up elsewhere meanwhile must not.
func TestAClaimThatWaitsStillLooksAround(t *testing.T) {
	f := newTimedFixture(t, oneStepYAML, map[string]sdk.Handler{"ok": okHandler}, slowTiming())
	worker := mustRegisterWorker(t, f.eng, "claimer")
	holder := f.hold(f.start(engine.CreateRunOptions{}).ID)
	claimed := make(chan []engine.ClaimedTask, 1)
	go func() {
		tasks, _ := f.eng.ClaimTasks(f.ctx, worker, 1)
		claimed <- tasks
	}()
	holder.waitUntilBlocking(1)
	later := f.start(engine.CreateRunOptions{}).ID
	select {
	case tasks := <-claimed:
		if len(tasks) != 1 || tasks[0].RunID != later {
			t.Errorf("claimed %v, want the task that turned up", tasks)
		}
	case <-time.After(soon):
		t.Error("the claim is still waiting for the busy run")
	}
}

// TestAWorkerIsNotWrittenOffInTheMiddleOfAClaim: the tasks a claim is about to
// take are not the worker's yet, so a sweep that did not wait for the claim would
// release nothing, and the claim would then lease them to a worker that is gone.
func TestAWorkerIsNotWrittenOffInTheMiddleOfAClaim(t *testing.T) {
	f := newTimedFixture(t, oneStepYAML, map[string]sdk.Handler{"ok": okHandler}, slowTiming())
	run := f.start(engine.CreateRunOptions{})
	worker := mustRegisterWorker(t, f.eng, "claiming")
	f.exec(`UPDATE workers SET last_heartbeat = now() - interval '1 hour' WHERE id = $1`, worker)

	// The claim has its locks and is about to write its first event.
	holder := f.begin()
	holder.exec(`LOCK TABLE events IN SHARE MODE`)
	claimed, swept := make(chan error, 1), make(chan error, 1)
	go func() { _, err := f.eng.ClaimTasks(f.ctx, worker, 1); claimed <- err }()
	holder.waitUntilBlocking(1)
	go func() { _, err := f.eng.Reap(f.ctx); swept <- err }()
	time.Sleep(30 * time.Millisecond)
	holder.commit()
	if err := <-claimed; err != nil && !errors.Is(err, engine.ErrWorkerLost) {
		t.Fatal(err)
	}
	if err := <-swept; err != nil {
		t.Fatal(err)
	}
	if status := workerStatus(t, f, worker); status != engine.WorkerLost {
		t.Fatalf("the worker is %s, want LOST", status)
	}
	if task := f.taskOf(run.ID); task.LeaseExpiresAt != nil && task.LeaseExpiresAt.After(time.Now()) {
		t.Error("a lost worker holds a lease")
	}
}

// TestARunThatCannotBeRecoveredDoesNotStopTheSweep: the definition of the oldest
// run was modified outside ReLab, which is an error each time the run is looked
// at. The sweep used to end there, and nothing younger was ever recovered.
func TestARunThatCannotBeRecoveredDoesNotStopTheSweep(t *testing.T) {
	for name, hash := range map[string]string{
		"another hash": "reverse(definition_hash)", "no hash to speak of": "'x'",
	} {
		t.Run(name, func(t *testing.T) { sweepPastABrokenRun(t, hash) })
	}
}

func sweepPastABrokenRun(t *testing.T, hash string) {
	t.Helper()
	f := newTimedFixture(t, oneStepYAML, map[string]sdk.Handler{"ok": okHandler}, slowTiming())
	broken, sound := f.start(engine.CreateRunOptions{}).ID, f.start(engine.CreateRunOptions{}).ID
	for _, run := range []uuid.UUID{broken, sound} {
		f.claimOne(mustRegisterWorker(t, f.eng, "gone"), engine.Run{ID: run})
	}
	f.exec(`UPDATE tasks SET lease_expires_at = now() - interval '1 minute' WHERE run_id = $1`, broken)
	f.exec(`UPDATE tasks SET lease_expires_at = now() - interval '1 second' WHERE run_id = $1`, sound)
	f.exec(`WITH modified AS (
			INSERT INTO workflows (id, name, version, definition_yaml, definition_hash)
			SELECT gen_random_uuid(), name || '-modified', version, definition_yaml, `+hash+`
			FROM workflows WHERE id = $2 RETURNING id
		) UPDATE runs SET workflow_id = (SELECT id FROM modified) WHERE id = $1`, broken, f.wf.ID)

	result, err := f.eng.Reap(f.ctx)
	if err == nil {
		t.Error("the sweep said nothing about the run it could not recover")
	}
	if status := f.taskOf(sound).Status; status != engine.TaskReady || result.TasksRequeued != 1 {
		t.Errorf("the other run's task is %s and %d were requeued, want READY and 1", status, result.TasksRequeued)
	}
}
