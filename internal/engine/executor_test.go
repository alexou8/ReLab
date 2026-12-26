package engine_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/engine"
	"github.com/alexou8/relab/internal/idem"
	"github.com/alexou8/relab/sdk"
)

// hooks are trigger points a test controls, in place of a scenario.
type hooks struct {
	point        func(point string, attempt int)
	beforeRecord func() error
	afterEffect  func() error
	duplicates   int
}

func (h *hooks) For(context.Context, uuid.UUID) (engine.TriggerPoints, error) { return h, nil }

func (h *hooks) Point(_ context.Context, point, _ string, attempt int) error {
	if h.point != nil {
		h.point(point, attempt)
	}
	return nil
}

func (h *hooks) BeforeRecord(context.Context, string, string, int, func()) error {
	if h.beforeRecord != nil {
		return h.beforeRecord()
	}
	return nil
}

func (h *hooks) AfterEffect(context.Context, string, string, int) error {
	if h.afterEffect != nil {
		return h.afterEffect()
	}
	return nil
}

func (h *hooks) ShouldDuplicate(string, int) bool {
	h.duplicates--
	return h.duplicates >= 0
}

const retriedYAML = `
name: retried
version: 1
steps:
  - name: only
    handler: ok
    timeout: 1s
    retry: {max_attempts: 3, initial_delay: 1ms, multiplier: 1, max_delay: 1ms, jitter: 0}
`

// makeDue makes the retry of a run's task claimable now.
func (f *fixture) makeDue(run engine.Run) {
	f.t.Helper()
	f.exec(`UPDATE tasks SET scheduled_at = now() - interval '1 second' WHERE run_id = $1 AND status = 'RETRYING'`, run.ID)
	if _, err := f.eng.Reap(f.ctx); err != nil {
		f.t.Fatal(err)
	}
}

// TestAnAttemptGivesUpOnlyItsOwnLease keeps a failed attempt busy after its
// record until the same worker has the next one in hand. Tasks used to be
// tracked without their attempt, so the first going away took the second's entry
// with it, and nothing renewed the second's lease again.
func TestAnAttemptGivesUpOnlyItsOwnLease(t *testing.T) {
	started, finish := make(chan struct{}), make(chan struct{})
	f := newTimedFixture(t, retriedYAML, map[string]sdk.Handler{
		"ok": func(_ context.Context, tc *sdk.TaskContext) (any, error) {
			if tc.Attempt == 1 {
				return nil, errors.New("try again")
			}
			close(started)
			<-finish
			return "done", nil
		},
	}, slowTiming())
	recorded, linger := make(chan struct{}), make(chan struct{})
	worker := mustRegisterWorker(t, f.eng, "both")
	x := engine.NewExecutor(f.eng, f.reg, worker, discardLogger()).WithFaults(&hooks{
		point: func(point string, attempt int) {
			if point == "after-task-finish" && attempt == 1 {
				close(recorded)
				<-linger
			}
		},
	})
	run := f.start(engine.CreateRunOptions{})
	first, second := make(chan error, 1), make(chan error, 1)
	claim := f.claimOne(worker, run)
	go func() { first <- x.Execute(f.ctx, claim) }()
	<-recorded
	f.makeDue(run)
	claim = f.claimOne(worker, run)
	go func() { second <- x.Execute(f.ctx, claim) }()
	<-started
	close(linger)
	if err := <-first; err != nil {
		t.Fatal(err)
	}

	f.exec(`UPDATE tasks SET lease_expires_at = now() + interval '1 minute' WHERE run_id = $1`, run.ID)
	if err := x.Renew(f.ctx); err != nil {
		t.Fatal(err)
	}
	var left float64
	if err := f.db.Conn().QueryRow(f.ctx, `
		SELECT extract(epoch FROM lease_expires_at - now()) FROM tasks WHERE run_id = $1`, run.ID).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if x.Active() != 1 || left < 120 {
		t.Errorf("%d attempts tracked, and the second's lease has %.0fs left: it was not renewed", x.Active(), left)
	}
	close(finish)
	if err := <-second; err != nil {
		t.Error(err)
	}
}

// TestARenewalThatLosesToTheRecordCancelsNothing commits a task's completion
// between a renewal being sent and answered. The answer is that the lease is
// gone, and it is gone because the task is done.
func TestARenewalThatLosesToTheRecordCancelsNothing(t *testing.T) {
	var f *fixture
	var lock *session
	renewed := make(chan error, 1)
	deliveries := 0
	f = newTimedFixture(t, retriedYAML, map[string]sdk.Handler{
		"ok": func(ctx context.Context, tc *sdk.TaskContext) (any, error) {
			if deliveries++; deliveries == 1 {
				lock.exec(`SELECT 1 FROM tasks WHERE run_id = $1 FOR UPDATE`, tc.RunID)
				return "done", nil
			}
			if err := <-renewed; err != nil {
				t.Errorf("the renewal failed: %v", err)
			}
			if err := context.Cause(ctx); err != nil {
				t.Errorf("the second delivery was cancelled: %v", err)
			}
			return "done", nil
		},
	}, slowTiming())
	worker := mustRegisterWorker(t, f.eng, "one")
	h := &hooks{}
	h.point = func(point string, _ int) {
		if point == "after-task-finish" {
			h.duplicates = 1
		}
	}
	x := engine.NewExecutor(f.eng, f.reg, worker, discardLogger()).WithFaults(h)
	run := f.start(engine.CreateRunOptions{})
	claim := f.claimOne(worker, run)
	lock = f.begin()
	executed := make(chan error, 1)
	go func() { executed <- x.Execute(f.ctx, claim) }()
	lock.waitUntilBlocking(1) // the completion, first in line
	go func() { renewed <- x.Renew(f.ctx) }()
	lock.waitUntilBlocking(2)
	lock.commit()
	if err := <-executed; err != nil {
		t.Fatal(err)
	}
	if deliveries != 2 {
		t.Errorf("%d deliveries, want 2", deliveries)
	}
}

// TestNothingComesBetweenAnEffectAndItsRecord looks at the ledger from both
// sides of the record. A fault that fails or delays the attempt used to strike
// first, and the retry then repeated an effect that had succeeded.
func TestNothingComesBetweenAnEffectAndItsRecord(t *testing.T) {
	broken := errors.New("injected")
	for name, fail := range map[string]struct{ before, after error }{
		"a crash that did not happen": {before: broken},
		"any other fault":             {after: broken},
	} {
		t.Run(name, func(t *testing.T) {
			var f *fixture
			var seen []int
			performed := 0
			look := func(err error) func() error {
				return func() error {
					n, countErr := idem.New(f.db).CountForRun(f.ctx, f.last)
					if countErr != nil {
						t.Error(countErr)
					}
					seen = append(seen, n)
					return err
				}
			}
			f = newTimedFixture(t, retriedYAML, map[string]sdk.Handler{
				"ok": func(ctx context.Context, tc *sdk.TaskContext) (any, error) {
					return tc.Do(ctx, "charge", func(context.Context) (any, error) {
						performed++
						return "charged", nil
					})
				},
			}, slowTiming())
			worker := mustRegisterWorker(t, f.eng, "one")
			x := engine.NewExecutor(f.eng, f.reg, worker, discardLogger()).
				WithFaults(&hooks{beforeRecord: look(fail.before), afterEffect: look(fail.after)})
			run := f.start(engine.CreateRunOptions{})
			f.last = run.ID
			for range 2 {
				if err := x.Execute(f.ctx, f.claimOne(worker, run)); err != nil {
					t.Fatal(err)
				}
				f.makeDue(run)
			}
			if performed != 1 {
				t.Errorf("the effect ran %d times", performed)
			}
			want := []int{0, 1}
			if fail.before != nil {
				want = []int{0}
			}
			if !slices.Equal(seen, want) {
				t.Errorf("the ledger held %v effects at the two points, want %v", seen, want)
			}
		})
	}
}

// TestAnEffectThatUsedUpItsTimeIsRecorded: the step's timeout bounds the work,
// and recording that the work was done is not the work.
func TestAnEffectThatUsedUpItsTimeIsRecorded(t *testing.T) {
	performed := 0
	f := newFixture(t, retriedYAML, map[string]sdk.Handler{
		"ok": func(ctx context.Context, tc *sdk.TaskContext) (any, error) {
			return tc.Do(ctx, "charge", func(ctx context.Context) (any, error) {
				performed++
				<-ctx.Done()
				return "charged", nil
			})
		},
	})
	ctx, cancel := context.WithTimeout(f.ctx, 30*time.Second)
	defer cancel()
	run, err := f.runs.Run(ctx, f.start(engine.CreateRunOptions{}).ID)
	if err != nil || run.Status != engine.RunSucceeded || performed != 1 {
		t.Errorf("run ended %s with the effect performed %d times (%v), want SUCCEEDED and 1", run.Status, performed, err)
	}
}
