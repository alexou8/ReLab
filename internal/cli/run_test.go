package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/alexou8/relab/internal/engine"
	"github.com/alexou8/relab/internal/fault"
	"github.com/alexou8/relab/internal/testsupport"
	"github.com/alexou8/relab/internal/workflow"
	"github.com/alexou8/relab/sdk"
)

// oneTask is an engine with a one-step workflow whose handler is given.
func oneTask(t *testing.T, work sdk.Handler) (*engine.Engine, *sdk.Registry, engine.Workflow, *workflow.Definition) {
	t.Helper()
	eng, err := engine.New(testsupport.DB(t), engine.Options{})
	if err != nil {
		t.Fatal(err)
	}
	reg := sdk.NewRegistry()
	reg.MustHandle("work", work)
	def, err := workflow.Parse([]byte("name: one\nversion: 1\nsteps:\n  - {name: work, handler: work}\n"), reg.Set())
	if err != nil {
		t.Fatal(err)
	}
	wf, err := eng.RegisterWorkflow(context.Background(), def)
	if err != nil {
		t.Fatal(err)
	}
	return eng, reg, wf, def
}

// TestAFailedRunExitsNonZeroInEitherFormat: with --json the command returned as
// soon as it had printed that the run had FAILED, and exited 0.
func TestAFailedRunExitsNonZeroInEitherFormat(t *testing.T) {
	eng, reg, wf, def := oneTask(t, func(context.Context, *sdk.TaskContext) (any, error) {
		return nil, sdk.Permanent(errors.New("no"))
	})
	ctx := context.Background()
	run, err := eng.CreateRun(ctx, wf, def, engine.CreateRunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.DriveWithFaults(ctx, run.ID, reg, nil); err != nil {
		t.Fatal(err)
	}
	if run, err = eng.RunByID(ctx, run.ID); err != nil || run.Status != engine.RunFailed {
		t.Fatalf("the run is %s: %v", run.Status, err)
	}
	for _, asJSON := range []bool{false, true} {
		var out strings.Builder
		cmd := &cobra.Command{}
		cmd.SetOut(&out)
		if err := reportRun(ctx, cmd, &global{json: asJSON}, eng, run, time.Second); !errors.Is(err, ErrAlreadyReported) {
			t.Errorf("json=%v: a failed run returned %v", asJSON, err)
		}
		if asJSON && !json.Valid([]byte(out.String())) {
			t.Errorf("not JSON:\n%s", out.String())
		}
	}
}

// TestAnInterruptedScenarioRunIsClosed: only this process may execute it, so
// once the process leaves nothing else will ever finish it.
func TestAnInterruptedScenarioRunIsClosed(t *testing.T) {
	ctx, interrupt := context.WithCancel(context.Background())
	defer interrupt()
	eng, reg, wf, def := oneTask(t, func(ctx context.Context, _ *sdk.TaskContext) (any, error) {
		interrupt()
		<-ctx.Done()
		return nil, ctx.Err()
	})
	scenario, err := fault.Build(fault.Scenario{Name: "nothing", Seed: 1})
	if err != nil {
		t.Fatal(err)
	}
	run, err := eng.CreateRun(ctx, wf, def, engine.CreateRunOptions{
		ScenarioName: scenario.Name, ScenarioHash: scenario.Hash, Exclusive: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := driveScenario(ctx, eng, reg, run.ID, scenario); !errors.Is(err, context.Canceled) {
		t.Errorf("the interrupted run returned %v", err)
	}
	if run, err = eng.RunByID(context.Background(), run.ID); err != nil || run.Status != engine.RunCancelled {
		t.Errorf("the run was left %s (%v), which nothing can ever execute", run.Status, err)
	}
}

// TestWorkerCommandsDoNotShareAnEnvironment: explore starts workers from
// several goroutines and adds a variable to each.
func TestWorkerCommandsDoNotShareAnEnvironment(t *testing.T) {
	db := testsupport.DB(t)
	eng, err := engine.New(db, engine.Options{})
	if err != nil {
		t.Fatal(err)
	}
	l, err := (&global{dsn: testsupport.DatabaseDSN(t, db)}).newLab(eng)
	if err != nil {
		t.Fatal(err)
	}
	l.WorkerOutput = io.Discard
	first, second := l.Worker(uuid.New(), "a"), l.Worker(uuid.New(), "b")
	first.Env = append(first.Env, "WHOSE=first")
	second.Env = append(second.Env, "WHOSE=second")
	if got := first.Env[len(first.Env)-1]; got != "WHOSE=first" {
		t.Errorf("one command's environment says %s after another's was extended", got)
	}
}

// TestAFailureIsReproducedUnderTheConditionsItWasFoundIn gives the printed command
// to the command it names.
func TestAFailureIsReproducedUnderTheConditionsItWasFoundIn(t *testing.T) {
	words := strings.Fields(reproduction("w.yaml", "relab-failures/f.yaml", 5, 90*time.Second))
	cmd := newTestCmd(&global{})
	if err := cmd.ParseFlags(words[2:]); err != nil {
		t.Fatal(err)
	}
	for flag, want := range map[string]string{
		"scenario": "relab-failures/f.yaml", "workers": "5", "timeout": "1m30s",
	} {
		if got := cmd.Flags().Lookup(flag).Value.String(); got != want {
			t.Errorf("--%s is %s, want %s", flag, got, want)
		}
	}
	if got := cmd.Flags().Args(); !slices.Equal(got, []string{"w.yaml"}) {
		t.Errorf("it runs %v", got)
	}
}
