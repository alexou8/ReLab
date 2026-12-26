package cli

import (
	"context"
	"errors"
	"testing"

	"github.com/alexou8/relab/internal/effect"
	"github.com/alexou8/relab/internal/engine"
	"github.com/alexou8/relab/internal/fault"
	"github.com/alexou8/relab/internal/idem"
	"github.com/alexou8/relab/internal/lab"
	"github.com/alexou8/relab/internal/testsupport"
	"github.com/alexou8/relab/internal/workflow"
	"github.com/alexou8/relab/sdk"
)

const effectTestWorkflow = `
name: effects
version: 1
steps:
  - name: work
    handler: work
    retry: {max_attempts: 3, initial_delay: 1ms, multiplier: 1, max_delay: 1ms, jitter: 0}
`

var errAttempt = errors.New("this attempt fails on purpose")

// TestDuplicateEffectsAreMeasured covers the cases the old arithmetic —
// attempts minus recorded effects minus suppressions — got wrong. performed
// counts what the handler really did, so each case checks the measurement
// against the truth and not only against an expected number.
func TestDuplicateEffectsAreMeasured(t *testing.T) {
	type world map[string]int
	perform := func(w world, op string) func(context.Context) (any, error) {
		return func(context.Context) (any, error) { w[op]++; return op, nil }
	}

	for _, c := range []struct {
		name       string
		handler    func(w world) sdk.Handler
		duplicates int
		executions int
	}{
		{
			// Two attempts, one effect, no suppression: the old count was 1.
			name: "an attempt that fails before its effect is not a duplicate",
			handler: func(w world) sdk.Handler {
				return func(ctx context.Context, tc *sdk.TaskContext) (any, error) {
					if tc.Attempt == 1 {
						return nil, errAttempt
					}
					return tc.Do(ctx, "a", perform(w, "a"))
				}
			},
			duplicates: 0, executions: 1,
		},
		{
			// Two attempts, two recorded effects, two suppressions: the old
			// count was negative, clamped to 0, and the repeat of c was hidden.
			name: "a duplicate is found among several effects per attempt",
			handler: func(w world) sdk.Handler {
				return func(ctx context.Context, tc *sdk.TaskContext) (any, error) {
					for _, op := range []string{"a", "b"} {
						if _, err := tc.Do(ctx, op, perform(w, op)); err != nil {
							return nil, err
						}
					}
					if _, err := tc.DoUnprotected(ctx, "c", perform(w, "c")); err != nil {
						return nil, err
					}
					if tc.Attempt == 1 {
						return nil, errAttempt
					}
					return "done", nil
				}
			},
			duplicates: 1, executions: 4,
		},
		{
			name: "several effects suppressed on a retry are not duplicates",
			handler: func(w world) sdk.Handler {
				return func(ctx context.Context, tc *sdk.TaskContext) (any, error) {
					for _, op := range []string{"a", "b"} {
						if _, err := tc.Do(ctx, op, perform(w, op)); err != nil {
							return nil, err
						}
					}
					if tc.Attempt == 1 {
						return nil, errAttempt
					}
					return "done", nil
				}
			},
			duplicates: 0, executions: 2,
		},
		{
			name: "an effect that failed did not happen, so its retry is the first",
			handler: func(w world) sdk.Handler {
				return func(ctx context.Context, tc *sdk.TaskContext) (any, error) {
					return tc.Do(ctx, "a", func(ctx context.Context) (any, error) {
						if tc.Attempt == 1 {
							return nil, errAttempt
						}
						return perform(w, "a")(ctx)
					})
				}
			},
			duplicates: 0, executions: 1,
		},
		{
			name: "a repeat the downstream recognised did not happen again",
			handler: func(w world) sdk.Handler {
				return func(ctx context.Context, tc *sdk.TaskContext) (any, error) {
					_, err := tc.DoUnprotected(ctx, "a", func(ctx context.Context) (any, error) {
						if w["a"] > 0 {
							return sdk.Deduplicated("receipt"), nil
						}
						return perform(w, "a")(ctx)
					})
					if err == nil && tc.Attempt == 1 {
						err = errAttempt
					}
					return nil, err
				}
			},
			duplicates: 0, executions: 1,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			db := testsupport.DB(t)
			eng, err := engine.New(db, engine.Options{})
			if err != nil {
				t.Fatalf("new engine: %v", err)
			}
			performed := world{}
			reg := sdk.NewRegistry()
			reg.MustHandle("work", c.handler(performed))
			def, err := workflow.Parse([]byte(effectTestWorkflow), reg.Set())
			if err != nil {
				t.Fatalf("parse workflow: %v", err)
			}
			wf, err := eng.RegisterWorkflow(ctx, def)
			if err != nil {
				t.Fatalf("register workflow: %v", err)
			}
			run, err := eng.CreateRun(ctx, wf, def, engine.CreateRunOptions{Seed: 1})
			if err != nil {
				t.Fatalf("create run: %v", err)
			}
			if err := eng.DriveWithFaults(ctx, run.ID, reg, nil); err != nil {
				t.Fatalf("drive run: %v", err)
			}

			outcome, err := (&lab.Lab{Engine: eng}).Evaluate(ctx, &fault.Scenario{Name: "effects", Seed: 1}, run.ID)
			if err != nil {
				t.Fatalf("evaluate run: %v", err)
			}
			report := outcome.Report
			happened, repeated := 0, 0
			for _, n := range performed {
				happened += n
				repeated += n - 1
			}
			if happened != c.executions || repeated != c.duplicates {
				t.Fatalf("the handler performed %v; the case is set up wrong", performed)
			}
			if report.DuplicateEffects != repeated {
				t.Errorf("reported %d duplicate effects, but %d really happened (%v)",
					report.DuplicateEffects, repeated, performed)
			}
			if report.EffectExecutions != happened {
				t.Errorf("reported %d executions, but %d really happened (%v)",
					report.EffectExecutions, happened, performed)
			}
		})
	}
}

// An effect that is entered and never heard of again counts as having happened.
// Reading it the other way would let a worker killed inside an effect hide the
// duplicate its retry causes.
func TestAnExecutionWithNoOutcomeCountsAsPerformed(t *testing.T) {
	ctx := context.Background()
	db := testsupport.DB(t)
	eng, err := engine.New(db, engine.Options{})
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	reg := sdk.NewRegistry()
	reg.MustHandle("work", func(context.Context, *sdk.TaskContext) (any, error) { return nil, nil })
	def, err := workflow.Parse([]byte(effectTestWorkflow), reg.Set())
	if err != nil {
		t.Fatalf("parse workflow: %v", err)
	}
	wf, err := eng.RegisterWorkflow(ctx, def)
	if err != nil {
		t.Fatalf("register workflow: %v", err)
	}
	run, err := eng.CreateRun(ctx, wf, def, engine.CreateRunOptions{Seed: 1})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}

	log := effect.NewLog(db)
	key := idem.NewKey(run.ID, "work", "a").String()
	for attempt, outcome := range map[int]effect.Status{1: effect.Started, 2: effect.Performed, 3: effect.Failed} {
		id, err := log.Begin(ctx, effect.Execution{
			RunID: run.ID, TaskName: "work", EffectKey: key, Attempt: attempt, Protected: true,
		})
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		if outcome == effect.Started {
			continue
		}
		if err := log.Finish(ctx, id, outcome); err != nil {
			t.Fatalf("finish: %v", err)
		}
	}

	got, err := log.Summarize(ctx, run.ID)
	if err != nil {
		t.Fatalf("summarize: %v", err)
	}
	if want := (effect.Summary{Executions: 2, Unresolved: 1, Duplicates: 1}); got != want {
		t.Errorf("summary is %+v, want %+v: the unresolved execution counts, the failed one does not",
			got, want)
	}
}
