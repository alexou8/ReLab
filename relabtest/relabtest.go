package relabtest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alexou8/relab/internal/engine"
	"github.com/alexou8/relab/internal/explore"
	"github.com/alexou8/relab/internal/fault"
	"github.com/alexou8/relab/internal/lab"
	"github.com/alexou8/relab/internal/testsupport"
	"github.com/alexou8/relab/internal/workflow"
)

// Options configures an exploration. The zero value is what `relab explore`
// does without flags.
type Options struct {
	// MaxRuns is how many crash points and pairs to try. Repeating and reducing
	// a failure is not counted. Default 48.
	MaxRuns int
	// Parallel is how many runs are in flight at once. Default 4.
	Parallel int
	// Workers is how many worker processes each run has. Default 2.
	Workers int
	// Confirm is how often a failure is repeated before it is believed.
	// Default 2.
	Confirm int
	// Seed fixes the retry delays of every run. Default 1.
	Seed int64
	// Timeout is how long one run may take before it counts as not completing.
	// Default one minute.
	Timeout time.Duration
	// SkipPairs tries single crash points only.
	SkipPairs bool
	// Strict fails the test on hazards too. Set it where the downstream is
	// meant to recognise repeats.
	Strict bool
	// AllowBroken returns what broke instead of failing the test, for a test
	// about a workflow that is known to break. An exploration that could not be
	// completed still fails.
	AllowBroken bool
	// FailuresDir is where the scenario of each failure is written. Default
	// "relab-failures", in the package's directory.
	FailuresDir string
}

func (o Options) withDefaults() Options {
	set(&o.MaxRuns, explore.DefaultMaxRuns)
	set(&o.Parallel, explore.DefaultParallel)
	set(&o.Workers, explore.DefaultWorkers)
	set(&o.Confirm, explore.DefaultConfirm)
	set(&o.Seed, explore.DefaultSeed)
	set(&o.Timeout, explore.DefaultTimeout)
	set(&o.FailuresDir, explore.DefaultOut)
	return o
}

func set[T comparable](option *T, value T) {
	var zero T
	if *option == zero {
		*option = value
	}
}

// closingTime is kept free before the test's deadline, so an exploration that
// runs out of it reports what it has instead of being killed with it.
const closingTime = 20 * time.Second

// Explore runs the workflow once undisturbed, then again for every crash point
// that run had, then for pairs of them, and fails the test if an invariant
// breaks or if not every point could be tried. The report is logged either way.
//
// The invariants are that the run completes, no task is lost, no effect
// performed through TaskContext.Do or DoUnprotected happens twice, and the
// journal is sound.
func Explore(t *testing.T, workflowFile string, opts Options) *Report {
	t.Helper()
	opts = opts.withDefaults()
	runner := newRunner(t, workflowFile)
	runner.Seed, runner.Workers, runner.Timeout = opts.Seed, opts.Workers, opts.Timeout

	ctx := t.Context()
	if deadline, ok := t.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline.Add(-closingTime))
		defer cancel()
	}
	result, err := explore.Explore(ctx, runner, explore.Options{
		MaxRuns: opts.MaxRuns, Parallel: opts.Parallel, Confirm: opts.Confirm, SkipPairs: opts.SkipPairs,
		MaxAttempts: func(task string) int { return runner.Definition.RetryFor(task).MaxAttempts },
	})
	if errors.Is(err, explore.ErrBaseline) {
		t.Fatalf("relabtest: %s: %v\nThere is nothing to explore until that is fixed.", workflowFile, err)
	}
	if err != nil {
		t.Fatalf("relabtest: %s: %v", workflowFile, err)
	}
	target := explore.Target{
		Dir: opts.FailuresDir, Workflow: filepath.ToSlash(workflowFile), Seed: opts.Seed,
		Command: func(path string) string {
			return fmt.Sprintf("relabtest.RunScenarioWith(t, %q, %q, relabtest.Options{Workers: %d, Timeout: %s})",
				filepath.ToSlash(workflowFile), filepath.ToSlash(path), opts.Workers, goDuration(opts.Timeout))
		},
	}
	for i := range result.Failures {
		if err := target.Write(runner.Definition.Name, &result.Failures[i]); err != nil {
			t.Errorf("relabtest: %v", err)
		}
	}
	full := explore.NewReport(runner.Definition.Name, runner.Definition.Version, opts.Seed, result)
	full.HazardsFail = opts.Strict
	t.Logf("\n%s", full.Human())
	switch code := full.ExitCode(); {
	case code == explore.ExitBroken && !opts.AllowBroken:
		t.Errorf("relabtest: %s broke; see the report above", workflowFile)
	case code == explore.ExitIncomplete, opts.AllowBroken && !full.Complete:
		t.Errorf("relabtest: %s was not explored completely; see the report above", workflowFile)
	}
	return newReport(full)
}

// Outcome is what one scenario run did.
type Outcome struct {
	RunID string
	// Passed reports that every assertion in the scenario held.
	Passed bool
	// Status is the run's final status, such as "SUCCEEDED".
	Status string
	// Effects is how many effects were performed, and DuplicateEffects how many
	// of those repeated an earlier one.
	Effects          int
	DuplicateEffects int
	LostTasks        int
	FaultsInjected   int
}

// goDuration writes a duration as Go source.
func goDuration(d time.Duration) string {
	for _, unit := range []struct {
		size time.Duration
		name string
	}{{time.Minute, "time.Minute"}, {time.Second, "time.Second"}, {time.Millisecond, "time.Millisecond"}} {
		if d%unit.size == 0 {
			return fmt.Sprintf("%d*%s", d/unit.size, unit.name)
		}
	}
	return fmt.Sprintf("time.Duration(%d)", d)
}

// scenarioTimeout is how long RunScenario waits for its run.
const scenarioTimeout = 2 * time.Minute

// RunScenario runs the workflow under one scenario file and fails the test
// unless the scenario's assertions hold and each of its faults fired where it
// was aimed. A scenario that declares expect_failures has to fail in exactly
// that way instead.
func RunScenario(t *testing.T, workflowFile, scenarioFile string) *Outcome {
	t.Helper()
	return RunScenarioWith(t, workflowFile, scenarioFile, Options{})
}

// RunScenarioWith is RunScenario with the number of workers and the time limit
// given, as Explore gives them for a failure it found. It takes no notice of the
// other options.
func RunScenarioWith(t *testing.T, workflowFile, scenarioFile string, opts Options) *Outcome {
	t.Helper()
	set(&opts.Workers, explore.DefaultWorkers)
	set(&opts.Timeout, scenarioTimeout)
	runner := newRunner(t, workflowFile)
	scenario, err := fault.LoadScenario(scenarioFile)
	if err != nil {
		t.Fatalf("relabtest: %v", err)
	}
	out, err := runner.Lab.Run(t.Context(), lab.Experiment{
		Workflow: runner.Workflow, Definition: runner.Definition, Scenario: scenario,
		Workers: opts.Workers, Timeout: opts.Timeout, CorrelationID: "relabtest",
	})
	if err != nil {
		t.Fatalf("relabtest: %s under %s: %v", workflowFile, scenarioFile, err)
	}
	report := out.Report
	t.Logf("\n%s", report.Human())
	switch {
	case out.TimedOut:
		t.Errorf("relabtest: the run did not finish within %s", opts.Timeout)
	case !report.Passed && !report.FailedAsDeclared:
		t.Errorf("relabtest: %s failed under %s", workflowFile, scenarioFile)
	}
	return &Outcome{
		RunID: report.RunID, Passed: report.Passed, Status: report.FinalState,
		Effects: report.EffectExecutions, DuplicateEffects: report.DuplicateEffects,
		LostTasks: report.LostTasks, FaultsInjected: report.FaultsInjected,
	}
}

// newRunner prepares a database of the test's own and a lab whose workers are
// this test binary.
func newRunner(t *testing.T, workflowFile string) *explore.LabRunner {
	t.Helper()
	if handlers == nil {
		t.Fatal("relabtest: call relabtest.Main from this package's TestMain; " +
			"without it there is no way to start a worker")
	}
	reg, err := handlers()
	if err != nil {
		t.Fatalf("relabtest: build the registry: %v", err)
	}
	raw, err := os.ReadFile(workflowFile)
	if err != nil {
		t.Fatalf("relabtest: %v", err)
	}
	// Before the database, so a typing mistake is reported even where the test
	// would be skipped.
	def, err := workflow.Parse(raw, reg.Set())
	if err != nil {
		t.Fatalf("relabtest: %s: %v", workflowFile, err)
	}
	db := testsupport.DB(t)
	timing, err := lab.Timing()
	if err != nil {
		t.Fatalf("relabtest: %v", err)
	}
	eng, err := engine.New(db, engine.Options{Timing: timing})
	if err != nil {
		t.Fatalf("relabtest: %v", err)
	}
	registered, err := eng.RegisterWorkflow(t.Context(), def)
	if err != nil {
		t.Fatalf("relabtest: %s: %v", workflowFile, err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("relabtest: locate the test binary: %v", err)
	}
	return &explore.LabRunner{
		Lab: &lab.Lab{
			Engine: eng, Registry: reg,
			Worker: workerCommand(self, testsupport.DatabaseDSN(t, db), timing),
		},
		Workflow: registered, Definition: def,
	}
}

// Report is what an exploration found.
type Report struct {
	Workflow string
	// Runs counts every run made, repeats included.
	Runs int
	// Complete reports that every single crash point was tried.
	Complete bool
	// Points holds one finding for each crash point, and Pairs one for each pair
	// that was tried out of PairsPossible.
	Points        []Finding
	Pairs         []Finding
	PairsPossible int
	Failures      []Failure

	full *explore.Report
}

// Finding is the verdict on one crash point, or on a pair.
type Finding struct {
	Points []Point
	// Verdict is one of "pass", "hazard", "fail", "unstable", "not-reached",
	// "not-run" and "error". docs/explore.md explains them.
	Verdict string
}

// Point is one place to disturb a workflow.
type Point struct {
	Task    string
	Attempt int
	// Kind is one of "after-claim", "after-start", "before-record",
	// "before-ack" and "duplicate".
	Kind string
	// Effect names the effect a "before-record" point follows.
	Effect string
}

// Failure is a broken invariant, with faults that cause it and of which none can
// be left out.
type Failure struct {
	Faults     []string
	Violations []string
	// Unstable reports that it did not break every time.
	Unstable bool
	// Scenario is the file it was written to, for RunScenario. The call that
	// repeats the conditions it was found under is in its first lines.
	Scenario string
}

func newReport(full *explore.Report) *Report {
	r := &Report{
		Workflow: full.Workflow, Runs: full.Runs, Complete: full.Complete,
		Points: findings(full.Points), Pairs: findings(full.Pairs),
		PairsPossible: full.PairsPossible, full: full,
	}
	for _, f := range full.Failures {
		public := Failure{Unstable: f.Verdict == explore.Unstable, Scenario: f.Scenario}
		for _, one := range f.Faults {
			public.Faults = append(public.Faults, one.String())
		}
		for _, v := range f.Violations {
			public.Violations = append(public.Violations, v.String())
		}
		r.Failures = append(r.Failures, public)
	}
	return r
}

func findings(all []explore.Finding) []Finding {
	out := make([]Finding, 0, len(all))
	for _, f := range all {
		public := Finding{Verdict: string(f.Verdict)}
		for _, p := range f.Points {
			public.Points = append(public.Points, Point{p.Task, p.Attempt, string(p.Kind), p.Effect})
		}
		out = append(out, public)
	}
	return out
}

// String renders the report as it was logged.
func (r *Report) String() string { return r.full.Human() }

// MarshalJSON writes what `relab explore --json` prints.
func (r *Report) MarshalJSON() ([]byte, error) { return json.Marshal(r.full) }
