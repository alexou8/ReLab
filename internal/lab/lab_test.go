package lab_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/engine"
	"github.com/alexou8/relab/internal/fault"
	"github.com/alexou8/relab/internal/lab"
	"github.com/alexou8/relab/internal/store"
	"github.com/alexou8/relab/internal/testsupport"
	"github.com/alexou8/relab/internal/workflow"
	"github.com/alexou8/relab/sdk"
)

const oneStep = "name: one\nversion: 1\nsteps:\n  - {name: work, handler: work}\n"

func experiment(t *testing.T, work sdk.Handler) (*lab.Lab, lab.Experiment) {
	t.Helper()
	eng, err := engine.New(testsupport.DB(t), engine.Options{})
	if err != nil {
		t.Fatal(err)
	}
	reg := sdk.NewRegistry()
	reg.MustHandle("work", work)
	def, err := workflow.Parse([]byte(oneStep), reg.Set())
	if err != nil {
		t.Fatal(err)
	}
	wf, err := eng.RegisterWorkflow(context.Background(), def)
	if err != nil {
		t.Fatal(err)
	}
	scenario, err := fault.Build(fault.Scenario{
		Name: "plain", Seed: 1, Assert: fault.Assertions{RunStatus: "SUCCEEDED"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return &lab.Lab{Engine: eng, Registry: reg}, lab.Experiment{
		Workflow: wf, Definition: def, Scenario: scenario, Timeout: 20 * time.Second,
	}
}

// TestARunThatNeverFinishesFailsItsReport: a report read without the timeout
// beside it, by a caller or from --json, must not say the run passed.
func TestARunThatNeverFinishesFailsItsReport(t *testing.T) {
	l, e := experiment(t, func(ctx context.Context, _ *sdk.TaskContext) (any, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	e.Timeout = 500 * time.Millisecond
	e.Scenario.Assert = fault.Assertions{}
	out, err := l.Run(context.Background(), e)
	if err != nil {
		t.Fatal(err)
	}
	if !out.TimedOut || out.Report.Passed {
		t.Errorf("timed out=%v passed=%v", out.TimedOut, out.Report.Passed)
	}
	if text := out.Report.Human(); !strings.Contains(text, "500ms") {
		t.Errorf("the report does not name the limit:\n%s", text)
	}
}

// TestEveryEffectIsReadBack: duplicates are looked for in this list, so one
// that fell off its end would be a clean verdict.
func TestEveryEffectIsReadBack(t *testing.T) {
	const many = 10_001
	l, e := experiment(t, func(context.Context, *sdk.TaskContext) (any, error) { return nil, nil })
	ctx := context.Background()
	out, err := l.Run(ctx, e)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Engine.DB().Conn().Exec(ctx, `
		INSERT INTO effect_executions (id, run_id, task_name, effect_key, attempt, worker_id, protected, status, finished_at)
		SELECT gen_random_uuid(), $1, 'work', 'k' || n, 1, $2, true, 'PERFORMED', now()
		FROM generate_series(1, $3) n`, out.RunID, uuid.New(), many); err != nil {
		t.Fatal(err)
	}
	if out, err = l.Evaluate(ctx, e.Scenario, out.RunID); err != nil {
		t.Fatal(err)
	}
	if len(out.Effects) != many || out.Report.EffectExecutions != many {
		t.Errorf("read back %d effects and counted %d, want %d", len(out.Effects), out.Report.EffectExecutions, many)
	}
}

// TestARunIsClosedHoweverSoonItFails: once a run exists it has to be closed, also
// when the next thing goes wrong before anything was executed. It is exclusive,
// so it would otherwise stay QUEUED for good. The next thing is asking the
// database for the time, which is made to fail once here.
func TestARunIsClosedHoweverSoonItFails(t *testing.T) {
	l, e := experiment(t, func(context.Context, *sdk.TaskContext) (any, error) { return nil, nil })
	ctx := context.Background()
	for _, sql := range []string{
		`CREATE SEQUENCE asked`,
		`CREATE FUNCTION public.clock_timestamp() RETURNS timestamptz VOLATILE LANGUAGE plpgsql AS $$
		 BEGIN
			IF EXISTS (SELECT 1 FROM runs) AND nextval('asked') = 1 THEN
				RAISE 'the clock has stopped';
			END IF;
			RETURN pg_catalog.clock_timestamp();
		 END $$`,
		`DO $$ BEGIN
			EXECUTE format('ALTER DATABASE %I SET search_path = public, pg_catalog', current_database());
		 END $$`,
	} {
		if _, err := l.Engine.DB().Conn().Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	db, err := store.Open(ctx, store.DefaultConfig(testsupport.DatabaseDSN(t, l.Engine.DB())))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if l.Engine, err = engine.New(db, engine.Options{}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Run(ctx, e); err == nil || !strings.Contains(err.Error(), "the clock has stopped") {
		t.Fatalf("Run returned %v, want the clock's error", err)
	}
	runs, err := l.Engine.ListRuns(ctx, engine.ListRunsOptions{})
	if err != nil || len(runs) != 1 {
		t.Fatalf("%d runs (%v), want 1", len(runs), err)
	}
	if runs[0].Status != engine.RunCancelled {
		t.Errorf("the run was left %s, want CANCELLED", runs[0].Status)
	}
}
