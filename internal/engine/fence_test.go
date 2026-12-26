package engine_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/config"
	"github.com/alexou8/relab/internal/engine"
	"github.com/alexou8/relab/internal/event"
	"github.com/alexou8/relab/internal/idem"
	"github.com/alexou8/relab/internal/store"
	"github.com/alexou8/relab/sdk"
)

// slowTiming has no window short enough to run out during a test. What is lost
// under it was taken.
func slowTiming() config.Timing {
	t := fastTiming()
	t.LeaseDuration, t.LeaseRenewInterval = time.Hour, 10*time.Minute
	return t
}

// revocations are the ways a lease ends before its holder is done with it.
var revocations = map[string]func(f *fixture, run engine.Run, worker uuid.UUID){
	// One sweep: the worker is written off and its lease revoked, and nothing
	// has handed the task on yet. That window is what the fence is for.
	"worker lost": func(f *fixture, _ engine.Run, worker uuid.UUID) {
		f.exec(`UPDATE workers SET last_heartbeat = now() - interval '1 hour' WHERE id = $1`, worker)
		if _, err := f.eng.Reap(f.ctx); err != nil {
			f.t.Fatal(err)
		}
		if got := workerStatus(f.t, f, worker); got != engine.WorkerLost {
			f.t.Fatalf("the worker is %s, want LOST", got)
		}
	},
	"worker stopped": func(f *fixture, _ engine.Run, worker uuid.UUID) {
		if err := f.eng.RetireWorker(f.ctx, worker); err != nil {
			f.t.Fatal(err)
		}
	},
	"lease run out": func(f *fixture, run engine.Run, _ uuid.UUID) {
		f.exec(`UPDATE tasks SET lease_expires_at = now() - interval '1 second'
			WHERE run_id = $1 AND lease_expires_at IS NOT NULL`, run.ID)
	},
	"run cancelled": func(f *fixture, run engine.Run, _ uuid.UUID) {
		if err := f.eng.CancelRun(f.ctx, run.ID, "test"); err != nil {
			f.t.Fatal(err)
		}
	},
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.db.Conn().Exec(f.ctx, sql, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) claimOne(worker uuid.UUID, run engine.Run) engine.ClaimedTask {
	f.t.Helper()
	claimed, err := f.eng.ClaimTasksForRun(f.ctx, worker, run.ID, 1)
	if err != nil || len(claimed) != 1 {
		f.t.Fatalf("claimed %d tasks: %v", len(claimed), err)
	}
	return claimed[0]
}

// TestAWorkerWithoutItsLeaseChangesNothing runs every write a worker makes
// about an attempt against every way of losing it. The claim and the renewal
// used to be refused to a worker written off, and starting and finishing not.
func TestAWorkerWithoutItsLeaseChangesNothing(t *testing.T) {
	start := func(f *fixture, worker uuid.UUID, task engine.ClaimedTask) error {
		return f.eng.StartTask(f.ctx, worker, task.Task, task.Handler)
	}
	writes := map[string]struct {
		started bool
		write   func(f *fixture, worker uuid.UUID, task engine.ClaimedTask) error
	}{
		"start": {false, start},
		"succeed": {true, func(f *fixture, worker uuid.UUID, task engine.ClaimedTask) error {
			return f.eng.CompleteTask(f.ctx, worker, task.Task, engine.Outcome{})
		}},
		"fail": {true, func(f *fixture, worker uuid.UUID, task engine.ClaimedTask) error {
			return f.eng.CompleteTask(f.ctx, worker, task.Task, engine.Outcome{Err: errors.New("no")})
		}},
		"renew": {true, func(f *fixture, worker uuid.UUID, task engine.ClaimedTask) error {
			renewed, _, err := f.eng.RenewLease(f.ctx, worker, []engine.Lease{task.Lease()})
			if err == nil && len(renewed) == 0 {
				err = engine.ErrLeaseLost
			}
			return err
		}},
	}
	for how, revoke := range revocations {
		for what, w := range writes {
			t.Run(what+" after "+how, func(t *testing.T) {
				f := newTimedFixture(t, linearYAML, map[string]sdk.Handler{"ok": okHandler}, slowTiming())
				run := f.start(engine.CreateRunOptions{})
				worker := mustRegisterWorker(t, f.eng, "stale")
				task := f.claimOne(worker, run)
				if w.started {
					if err := start(f, worker, task); err != nil {
						t.Fatal(err)
					}
				}
				revoke(f, run, worker)
				before := f.types(run.ID)

				err := w.write(f, worker, task)
				if !errors.Is(err, engine.ErrLeaseLost) && !errors.Is(err, engine.ErrWorkerLost) {
					t.Errorf("got %v, want the lease to be reported lost", err)
				}
				if after := f.types(run.ID); !slices.Equal(before, after) {
					t.Errorf("the journal went on: %v", after[len(before):])
				}
			})
		}
	}
}

// TestACompletionWaitsForTheSweepThatDecidesIt commits a sweep between the
// moment a completion asks about its worker and the moment it is answered.
func TestACompletionWaitsForTheSweepThatDecidesIt(t *testing.T) {
	f := newTimedFixture(t, linearYAML, map[string]sdk.Handler{"ok": okHandler}, slowTiming())
	run := f.start(engine.CreateRunOptions{})
	worker := mustRegisterWorker(t, f.eng, "swept")
	task := f.claimOne(worker, run)
	if err := f.eng.StartTask(f.ctx, worker, task.Task, task.Handler); err != nil {
		t.Fatal(err)
	}
	sweep := f.begin()
	sweep.exec(`SELECT 1 FROM workers WHERE id = $1 FOR UPDATE`, worker)
	sweep.exec(`UPDATE workers SET status = 'LOST' WHERE id = $1`, worker)
	sweep.exec(`UPDATE tasks SET lease_expires_at = now() WHERE worker_id = $1`, worker)

	completed := make(chan error, 1)
	go func() { completed <- f.eng.CompleteTask(f.ctx, worker, task.Task, engine.Outcome{}) }()
	sweep.waitUntilBlocking(1)
	sweep.commit()
	if err := <-completed; !errors.Is(err, engine.ErrLeaseLost) {
		t.Errorf("the completion got %v, want ErrLeaseLost", err)
	}
	if slices.Contains(f.types(run.ID), event.TaskSucceeded) {
		t.Error("a worker written off a moment earlier completed the task")
	}
}

// TestARenewalIsForOneAttempt: a worker may hold a later attempt of a task it
// failed. What still belongs to the earlier one must not keep the later alive.
func TestARenewalIsForOneAttempt(t *testing.T) {
	const yaml = `
name: retried
version: 1
steps:
  - name: only
    handler: ok
    retry: {max_attempts: 3, initial_delay: 1ms, multiplier: 1, max_delay: 1ms, jitter: 0}
`
	f := newTimedFixture(t, yaml, map[string]sdk.Handler{"ok": okHandler}, slowTiming())
	run := f.start(engine.CreateRunOptions{})
	worker := mustRegisterWorker(t, f.eng, "both")
	first := f.claimOne(worker, run)
	if err := f.eng.StartTask(f.ctx, worker, first.Task, first.Handler); err != nil {
		t.Fatal(err)
	}
	if err := f.eng.CompleteTask(f.ctx, worker, first.Task, engine.Outcome{Err: errors.New("again")}); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE tasks SET scheduled_at = now() - interval '1 second' WHERE run_id = $1`, run.ID)
	if _, err := f.eng.Reap(f.ctx); err != nil {
		t.Fatal(err)
	}
	second := f.claimOne(worker, run)
	renewed, _, err := f.eng.RenewLease(f.ctx, worker, []engine.Lease{first.Lease(), second.Lease()})
	if err != nil || !slices.Equal(renewed, []engine.Lease{second.Lease()}) {
		t.Errorf("renewed %v (%v), want only %v", renewed, err, second.Lease())
	}
}

// TestNoEffectBeginsWithoutTheLease: a handler that ignores its context can
// still call Do. Its worker has been written off, the next attempt may already
// be at work, and an effect not begun is the only one that can be prevented.
func TestNoEffectBeginsWithoutTheLease(t *testing.T) {
	for _, protected := range []bool{true, false} {
		performed := 0
		var f *fixture
		f = newTimedFixture(t, linearYAML, map[string]sdk.Handler{
			"ok": func(ctx context.Context, tc *sdk.TaskContext) (any, error) {
				if err := f.eng.RetireWorker(ctx, f.runs.WorkerID()); err != nil {
					return nil, err
				}
				do := tc.DoUnprotected
				if protected {
					do = tc.Do
				}
				_, err := do(context.WithoutCancel(ctx), "charge", func(context.Context) (any, error) {
					performed++
					return "charged", nil
				})
				if !errors.Is(err, engine.ErrLeaseLost) {
					t.Errorf("the effect was answered with %v, want ErrLeaseLost", err)
				}
				return nil, err
			},
		}, slowTiming())
		run := f.start(engine.CreateRunOptions{})
		if _, err := f.runs.Run(f.ctx, run.ID); !errors.Is(err, engine.ErrWorkerLost) {
			t.Errorf("Run returned %v, want ErrWorkerLost", err)
		}
		if performed != 0 {
			t.Errorf("protected=%v: an effect was performed for a worker that had been written off", protected)
		}
	}
}

// TestAnEffectPerformedAsTheLeaseWentIsStillRecorded is the exception to the
// fence, and the reason for it. The effect has happened. Refusing to record it
// would not undo it, only make the next attempt perform it again.
func TestAnEffectPerformedAsTheLeaseWentIsStillRecorded(t *testing.T) {
	performed := 0
	var f *fixture
	f = newTimedFixture(t, linearYAML, map[string]sdk.Handler{
		"ok": func(ctx context.Context, tc *sdk.TaskContext) (any, error) {
			return tc.Do(ctx, "charge", func(ctx context.Context) (any, error) {
				performed++
				return "charged", f.eng.RetireWorker(ctx, f.runs.WorkerID())
			})
		},
	}, slowTiming())
	run := f.start(engine.CreateRunOptions{})
	if _, err := f.runs.Run(f.ctx, run.ID); !errors.Is(err, engine.ErrWorkerLost) {
		t.Errorf("Run returned %v, want ErrWorkerLost", err)
	}
	if n, err := idem.New(f.db).CountForRun(f.ctx, run.ID); err != nil || n != 1 || performed != 1 {
		t.Errorf("performed %d times and recorded %d (%v), want 1 and 1", performed, n, err)
	}
	var status string
	if err := f.db.Conn().QueryRow(f.ctx,
		`SELECT status FROM effect_executions WHERE run_id = $1`, run.ID).Scan(&status); err != nil || status != "PERFORMED" {
		t.Errorf("the execution was left %q (%v)", status, err)
	}
}

// TestARunEndsWhenItsEndIsCommitted holds the run's row until the clock has
// moved on. A run used to be dated from before the wait, so one that closed
// after a deadline claimed to have made it.
func TestARunEndsWhenItsEndIsCommitted(t *testing.T) {
	ends := map[string]func(f *fixture, eng *engine.Engine, worker uuid.UUID, task engine.ClaimedTask) error{
		"completed": func(f *fixture, eng *engine.Engine, worker uuid.UUID, task engine.ClaimedTask) error {
			return eng.CompleteTask(f.ctx, worker, task.Task, engine.Outcome{Err: errors.New("no"), Permanent: true})
		},
		"cancelled": func(f *fixture, eng *engine.Engine, _ uuid.UUID, task engine.ClaimedTask) error {
			return eng.CancelRun(f.ctx, task.RunID, "test")
		},
	}
	for name, end := range ends {
		t.Run(name, func(t *testing.T) {
			f := newTimedFixture(t, linearYAML, map[string]sdk.Handler{"ok": okHandler}, slowTiming())
			run := f.start(engine.CreateRunOptions{})
			worker := mustRegisterWorker(t, f.eng, "late")
			task := f.claimOne(worker, run)
			if err := f.eng.StartTask(f.ctx, worker, task.Task, task.Handler); err != nil {
				t.Fatal(err)
			}
			clock := newTestClock(time.Now())
			eng, err := engine.New(f.db, engine.Options{Timing: slowTiming(), Logger: discardLogger(), Clock: clock.now})
			if err != nil {
				t.Fatal(err)
			}
			holder := f.begin()
			holder.exec(`SELECT 1 FROM runs WHERE id = $1 FOR UPDATE`, run.ID)
			ended := make(chan error, 1)
			go func() { ended <- end(f, eng, worker, task) }()
			holder.waitUntilBlocking(1)
			deadline := clock.now().Add(time.Second)
			clock.advance(time.Minute)
			holder.commit()
			if err := <-ended; err != nil {
				t.Fatal(err)
			}
			final, err := f.eng.RunByID(f.ctx, run.ID)
			if err != nil || final.CompletedAt == nil {
				t.Fatalf("the run is still open (%v)", err)
			}
			if !final.CompletedAt.After(deadline) {
				t.Errorf("the run ended a minute late and is dated %s before the deadline",
					deadline.Sub(*final.CompletedAt))
			}
		})
	}
}

// TestALocalRunRecoversItsOwnLostLease: `relab run` needs nothing else running,
// so nothing else will hand back a lease that ran out under it.
func TestALocalRunRecoversItsOwnLostLease(t *testing.T) {
	calls := 0
	var f *fixture
	f = newTimedFixture(t, linearYAML, map[string]sdk.Handler{
		"ok": func(ctx context.Context, tc *sdk.TaskContext) (any, error) {
			if calls++; calls == 1 {
				f.exec(`UPDATE tasks SET lease_expires_at = now() - interval '1 second' WHERE run_id = $1 AND task_name = $2`,
					tc.RunID, tc.TaskName)
			}
			return "done", nil
		},
	}, slowTiming())
	ctx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
	defer cancel()
	run, err := f.runs.Run(ctx, f.start(engine.CreateRunOptions{}).ID)
	if err != nil || run.Status != engine.RunSucceeded || calls != 3 {
		t.Errorf("run ended %s after %d calls (%v), want SUCCEEDED after 3", run.Status, calls, err)
	}
}

// testClock is a clock a test moves.
type testClock struct {
	mu sync.Mutex
	at time.Time
}

func newTestClock(at time.Time) *testClock { return &testClock{at: at} }

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

// session is a transaction a test holds open to decide an interleaving.
type session struct {
	f    *fixture
	tx   store.Conn
	stop func()
	done chan error
}

func (f *fixture) begin() *session {
	f.t.Helper()
	stop := make(chan struct{})
	s := &session{f: f, stop: sync.OnceFunc(func() { close(stop) }), done: make(chan error, 1)}
	// A test that fails half-way must not leave its locks to block the clean-up.
	f.t.Cleanup(s.stop)
	ready := make(chan struct{})
	go func() {
		s.done <- f.db.InTx(f.ctx, func(ctx context.Context, tx store.Conn) error {
			s.tx = tx
			close(ready)
			<-stop
			return nil
		})
	}()
	select {
	case <-ready:
	case err := <-s.done:
		f.t.Fatal(err)
	}
	return s
}

func (s *session) exec(sql string, args ...any) {
	s.f.t.Helper()
	if _, err := s.tx.Exec(s.f.ctx, sql, args...); err != nil {
		s.f.t.Fatal(err)
	}
}

// waitUntilBlocking returns once n other sessions are waiting for a lock, which
// is where the interleaving under test begins.
func (s *session) waitUntilBlocking(n int) {
	s.f.t.Helper()
	waitFor(s.f.t, 10*time.Second, func() bool {
		var waiting int
		if err := s.f.db.Conn().QueryRow(s.f.ctx, `
			SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
			s.f.t.Fatal(err)
		}
		return waiting >= n
	})
}

func (s *session) commit() {
	s.f.t.Helper()
	s.stop()
	if err := <-s.done; err != nil {
		s.f.t.Fatal(err)
	}
}
