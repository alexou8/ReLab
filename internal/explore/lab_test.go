package explore_test

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/alexou8/relab/internal/engine"
	"github.com/alexou8/relab/internal/explore"
	"github.com/alexou8/relab/internal/fault"
	"github.com/alexou8/relab/internal/lab"
	"github.com/alexou8/relab/internal/testsupport"
	"github.com/alexou8/relab/internal/workflow"
	"github.com/alexou8/relab/sdk"
)

// TestRunningOutOfTimeSaysOnWhat: a failure is reduced by leaving faults out
// for as long as it stays the same one. Two delays that each outlast the limit
// used to look like one failure, so leaving the first out went unnoticed.
func TestRunningOutOfTimeSaysOnWhat(t *testing.T) {
	ctx := context.Background()
	eng, err := engine.New(testsupport.DB(t), engine.Options{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	reg := sdk.NewRegistry()
	reg.MustHandle("ok", func(context.Context, *sdk.TaskContext) (any, error) { return nil, nil })
	reg.MustHandle("no", func(context.Context, *sdk.TaskContext) (any, error) {
		return nil, sdk.Permanent(context.Canceled)
	})
	runner := func(yaml string) *explore.LabRunner {
		def, err := workflow.Parse([]byte(yaml), reg.Set())
		if err != nil {
			t.Fatal(err)
		}
		wf, err := eng.RegisterWorkflow(ctx, def)
		if err != nil {
			t.Fatal(err)
		}
		return &explore.LabRunner{
			Lab: &lab.Lab{Engine: eng, Registry: reg}, Workflow: wf, Definition: def, Seed: 1, Timeout: 2 * time.Second,
		}
	}
	subject := func(r *explore.LabRunner, invariant string, delayed ...string) string {
		t.Helper()
		var faults []fault.Fault
		for _, task := range delayed {
			faults = append(faults, fault.Fault{
				Type: fault.Latency, At: fault.AfterTaskStart, Target: fault.Target{Task: task, Attempt: 1},
				Params: map[string]any{"duration": "1m"},
			})
		}
		trial, err := r.Run(ctx, faults)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range trial.Violations {
			if v.Invariant == invariant {
				return v.Subject
			}
		}
		t.Fatalf("%s was not broken: %v", invariant, trial.Violations)
		return ""
	}

	chain := runner("name: chain\nversion: 1\nsteps:\n  - {name: b, handler: ok}\n  - {name: a, handler: ok, depends_on: [b]}\n")
	if got := subject(chain, explore.RunCompletes, "b", "a"); got != "time limit: a, b" {
		t.Errorf("stuck on the first task, the subject is %q", got)
	}
	if got := subject(chain, explore.RunCompletes, "a"); got != "time limit: a" {
		t.Errorf("stuck on the second task, the subject is %q", got)
	}
	failing := runner("name: failing\nversion: 1\nsteps:\n  - {name: fine, handler: ok}\n  - {name: bad, handler: no}\n")
	if got := subject(failing, explore.NoLostTasks); got != "bad" {
		t.Errorf("one task was lost and the subject is %q", got)
	}
}
