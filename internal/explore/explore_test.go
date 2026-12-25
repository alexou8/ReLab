package explore_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/alexou8/relab/internal/explore"
	"github.com/alexou8/relab/internal/fault"
)

// fake is a workflow whose behaviour under faults is a function, so that what
// exploration concludes can be compared with what is known to be true.
type fake struct {
	attempts []explore.Attempt
	// breaks returns the invariant a set of faults breaks, or "".
	breaks func(faults []fault.Fault, call int) string

	mu    sync.Mutex
	calls int
	most  int
	now   int
}

func (f *fake) Run(_ context.Context, faults []fault.Fault) (*explore.Trial, error) {
	f.mu.Lock()
	f.calls++
	f.now++
	f.most = max(f.most, f.now)
	call := f.calls
	f.mu.Unlock()
	defer func() { f.mu.Lock(); f.now--; f.mu.Unlock() }()

	t := &explore.Trial{RunID: fmt.Sprint(call), Attempts: f.attempts}
	broken := f.breaks(faults, call)
	switch {
	case broken == "error":
		return nil, errors.New("no database")
	case broken == "missed":
		t.Missed = "fault 1 never fired"
	case broken != "":
		t.Violations = []explore.Violation{{Invariant: broken, Detail: "it broke"}}
		if broken == explore.NoDuplicateEffects {
			t.Repeats = map[explore.EffectID]int{{Task: "charge", Op: "pay"}: 1}
		}
	}
	return t, nil
}

func threeSteps(protected bool) []explore.Attempt {
	return []explore.Attempt{
		{Task: "import", Number: 1},
		{Task: "charge", Number: 1, Effects: []explore.Effect{{Op: "pay", Protected: protected}}},
		{Task: "report", Number: 1},
	}
}

func options() explore.Options {
	return explore.Options{MaxRuns: 1000, Parallel: 4, Confirm: 2,
		MaxAttempts: func(string) int { return 3 }}
}

// hits reports whether a fault set contains a crash at a point of a task.
func hits(faults []fault.Fault, task string, attempt int, at fault.Point) bool {
	return slices.ContainsFunc(faults, func(f fault.Fault) bool {
		return f.Type == fault.WorkerCrash && f.Target.Task == task &&
			f.Target.Attempt == attempt && f.At == at
	})
}

func TestPointsComeFromWhatTheRunDid(t *testing.T) {
	points := explore.PointsOf([]explore.Attempt{
		{Task: "a", Number: 1}, {Task: "a", Number: 2, Effects: []explore.Effect{{Op: "x"}, {Op: "y"}}},
	})
	// Four per attempt, plus one for each effect the second attempt had.
	if len(points) != 10 {
		t.Fatalf("got %d points, want 10: %v", len(points), points)
	}
	for _, p := range points {
		if f := p.Fault(); !f.Type.Supports(f.At) || f.Target.Attempt != p.Attempt {
			t.Errorf("%s became an impossible fault %s", p, f)
		}
	}
}

func TestPairsAreWorthTrying(t *testing.T) {
	survivors := explore.PointsOf(threeSteps(true))
	limit := 2
	pairs := explore.PairsOf(survivors, func(string) int { return limit })
	seen := map[string]bool{}
	for _, pair := range pairs {
		key := fmt.Sprint(pair)
		if seen[key] {
			t.Errorf("%v is listed twice", pair)
		}
		seen[key] = true
		if a, b := pair[0], pair[1]; a.Task == b.Task {
			if b.Attempt != a.Attempt+1 {
				t.Errorf("%v does not strike the recovery from the first fault", pair)
			}
			if b.Kind != explore.Duplicate {
				t.Errorf("%v uses up the task's %d attempts, so the run is meant to fail", pair, limit)
			}
		}
	}
	// A truncated list must still have touched every combination of tasks.
	limit = 3
	combinations := map[string]bool{}
	for _, pair := range explore.PairsOf(survivors, func(string) int { return limit })[:6] {
		combinations[pair[0].Task+pair[1].Task] = true
	}
	if len(combinations) != 6 {
		t.Errorf("the first 6 pairs cover %d combinations of tasks, want all 6", len(combinations))
	}
	first := fmt.Sprint(explore.PairsOf(survivors, func(string) int { return 3 }))
	if again := fmt.Sprint(explore.PairsOf(survivors, func(string) int { return 3 })); again != first {
		t.Error("the order changed between two calls; a limited run would not repeat")
	}
}

// TestTheKnownWindowIsAHazardOnlyWhenItIsTheKnownWindow is the line between an
// honest limit and an excuse.
func TestTheKnownWindowIsAHazardOnlyWhenItIsTheKnownWindow(t *testing.T) {
	verdictOf := func(protected bool, at fault.Point) explore.Verdict {
		f := &fake{attempts: threeSteps(protected), breaks: func(faults []fault.Fault, _ int) string {
			if hits(faults, "charge", 1, at) {
				return explore.NoDuplicateEffects
			}
			return ""
		}}
		opts := options()
		opts.SkipPairs = true
		result, err := explore.Explore(context.Background(), f, opts)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range result.Points {
			if p.Verdict != explore.Passed {
				return p.Verdict
			}
		}
		return explore.Passed
	}
	if got := verdictOf(true, fault.AfterEffect); got != explore.Hazard {
		t.Errorf("a protected effect lost before its record is %s, want a hazard", got)
	}
	if got := verdictOf(false, fault.AfterEffect); got != explore.Failed {
		t.Errorf("an unprotected effect repeated is %s, want a failure: Do would have helped", got)
	}
	if got := verdictOf(true, fault.BeforeTaskAck); got != explore.Failed {
		t.Errorf("a recorded effect repeated is %s, want a failure: the ledger did not work", got)
	}
}

func TestAFailureOnlyAPairShowsIsFoundAndIsMinimal(t *testing.T) {
	f := &fake{attempts: threeSteps(true), breaks: func(faults []fault.Fault, _ int) string {
		if hits(faults, "report", 1, fault.AfterTaskStart) && hits(faults, "report", 2, fault.AfterTaskStart) {
			return explore.RunCompletes
		}
		return ""
	}}
	result, err := explore.Explore(context.Background(), f, options())
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Failures) != 1 {
		t.Fatalf("found %d failures, want the one that is there", len(result.Failures))
	}
	got := result.Failures[0]
	if len(got.Faults) != 2 || got.Verdict != explore.Failed || got.Reproduced != 2 {
		t.Fatalf("reported %+v, want both faults, reproduced twice", got)
	}
	if f.most > 4 {
		t.Errorf("%d runs were in flight at once, want at most 4", f.most)
	}
}

func TestAFailureThatDoesNotRepeatIsUnstable(t *testing.T) {
	failed := false
	f := &fake{attempts: threeSteps(true), breaks: func(faults []fault.Fault, _ int) string {
		if hits(faults, "import", 1, fault.AfterTaskStart) && len(faults) == 1 && !failed {
			failed = true
			return explore.NoLostTasks
		}
		return ""
	}}
	opts := options()
	opts.Parallel = 1
	opts.SkipPairs = true
	result, err := explore.Explore(context.Background(), f, opts)
	if err != nil {
		t.Fatal(err)
	}
	report := explore.NewReport("w", 1, 1, result)
	if len(result.Failures) != 1 || result.Failures[0].Verdict != explore.Unstable {
		t.Fatalf("reported %+v, want one unstable failure", result.Failures)
	}
	if report.Counts["points"][explore.Unstable] != 1 || report.ExitCode() != explore.ExitBroken {
		t.Errorf("counts %v, exit %d; something that breaks one time in three breaks",
			report.Counts, report.ExitCode())
	}
	if !strings.Contains(report.Human(), "UNSTABLE") {
		t.Error("the report does not say the failure was unstable")
	}
}

// TestARepeatThatCouldNotRunIsNotEvidence: a database that goes away between a
// failure and its repeats says nothing about whether the failure is stable.
func TestARepeatThatCouldNotRunIsNotEvidence(t *testing.T) {
	seen := false
	f := &fake{attempts: threeSteps(true), breaks: func(faults []fault.Fault, _ int) string {
		if !hits(faults, "import", 1, fault.AfterTaskStart) {
			return ""
		}
		if seen {
			return "error"
		}
		seen = true
		return explore.RunCompletes
	}}
	opts := options()
	opts.Parallel, opts.SkipPairs = 1, true
	result, err := explore.Explore(context.Background(), f, opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Failures) != 1 || result.Failures[0].Verdict != explore.Failed || result.Failures[0].Repeats != 0 {
		t.Fatalf("reported %+v, want a failure nobody could repeat", result.Failures)
	}
	if text := explore.NewReport("w", 1, 1, result).Human(); !strings.Contains(text, "could not be repeated") {
		t.Errorf("the report does not say so:\n%s", text)
	}
}

func TestMinimizeFindsTheFaultsThatMatter(t *testing.T) {
	crash := func(task string, attempt int) fault.Fault {
		return fault.Fault{Type: fault.WorkerCrash, At: fault.AfterTaskStart,
			Target: fault.Target{Task: task, Attempt: attempt}}
	}
	f := &fake{attempts: threeSteps(true), breaks: func(faults []fault.Fault, _ int) string {
		if hits(faults, "b", 1, fault.AfterTaskStart) && hits(faults, "g", 1, fault.AfterTaskStart) {
			return explore.RunCompletes
		}
		if hits(faults, "c", 1, fault.AfterTaskStart) && len(faults) < 4 {
			return explore.NoLostTasks // a different failure, not a smaller one
		}
		return ""
	}}
	tasks := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
	noisy := make([]fault.Fault, 0, len(tasks))
	for _, task := range tasks {
		noisy = append(noisy, crash(task, 1))
	}
	failure, _, err := explore.Minimize(context.Background(), f, noisy, options())
	if err != nil {
		t.Fatal(err)
	}
	if len(failure.Faults) != 2 || failure.Faults[0].Target.Task != "b" || failure.Faults[1].Target.Task != "g" {
		t.Fatalf("reduced to %v, want the crashes on b and g", failure.Faults)
	}
	if f.calls > 40 {
		t.Errorf("it took %d runs to reduce 8 faults", f.calls)
	}
	if none, _, err := explore.Minimize(context.Background(), f, noisy[3:4], options()); err != nil || none != nil {
		t.Errorf("a scenario that breaks nothing gave %+v, %v", none, err)
	}
}

func TestTheReportSaysWhatWasNotDone(t *testing.T) {
	clean := func([]fault.Fault, int) string { return "" }
	explored := func(f *fake, maxRuns int) *explore.Report {
		opts := options()
		opts.MaxRuns = maxRuns
		result, err := explore.Explore(context.Background(), f, opts)
		if err != nil {
			t.Fatal(err)
		}
		return explore.NewReport("w", 1, 1, result)
	}

	short := explored(&fake{attempts: threeSteps(true), breaks: clean}, 5)
	if short.Complete || short.ExitCode() != explore.ExitIncomplete ||
		short.Counts["points"][explore.NotRun] != 8 {
		t.Errorf("5 of 13 points tried: complete=%v exit=%d counts=%v", short.Complete, short.ExitCode(), short.Counts)
	}
	capped := explored(&fake{attempts: threeSteps(true), breaks: clean}, 20)
	if capped.ExitCode() != explore.ExitClean || len(capped.Pairs) != 7 {
		t.Errorf("every point and 7 pairs tried: exit=%d pairs=%d", capped.ExitCode(), len(capped.Pairs))
	}
	missed := explored(&fake{attempts: threeSteps(true), breaks: func(faults []fault.Fault, _ int) string {
		if hits(faults, "report", 1, fault.BeforeTaskAck) {
			return "missed"
		}
		return ""
	}}, 13)
	if missed.ExitCode() != explore.ExitIncomplete || missed.Counts["points"][explore.NotReached] != 1 {
		t.Errorf("a fault that never fired was not reported as such: %v", missed.Counts)
	}
	dead := explored(&fake{attempts: threeSteps(true), breaks: func(faults []fault.Fault, _ int) string {
		if len(faults) > 0 {
			return "error"
		}
		return ""
	}}, 1000)
	if dead.ExitCode() != explore.ExitIncomplete || dead.Runs > 12 {
		t.Errorf("exit %d after %d runs against a database that is gone", dead.ExitCode(), dead.Runs)
	}

	for name, r := range map[string]*explore.Report{"short": short, "capped": capped, "missed": missed} {
		text := r.Human()
		raw, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range r.NotCovered {
			if !strings.Contains(text, line) || !strings.Contains(string(raw), "not_covered") {
				t.Errorf("%s: the report does not say it did not cover %q", name, line)
			}
		}
	}
	if !strings.Contains(capped.Human(), "not proof of correctness") {
		t.Error("a clean report reads like a proof")
	}
}

func TestAWorkflowThatFailsUndisturbedIsNotExplored(t *testing.T) {
	f := &fake{attempts: threeSteps(true), breaks: func([]fault.Fault, int) string { return explore.RunCompletes }}
	if _, err := explore.Explore(context.Background(), f, options()); !errors.Is(err, explore.ErrBaseline) {
		t.Fatalf("got %v, want ErrBaseline", err)
	}
	if f.calls != 1 {
		t.Errorf("%d runs were made after the baseline had already failed", f.calls-1)
	}
}

func TestAFailureIsWrittenAsAScenario(t *testing.T) {
	failure := &explore.Failure{
		Faults: []fault.Fault{
			explore.Point{Task: "charge", Attempt: 1, Kind: explore.BeforeRecord, Effect: "Pay It"}.Fault(),
			explore.Point{Task: "charge", Attempt: 2, Kind: explore.BeforeAck}.Fault(),
		},
		Verdict: explore.Failed, Repeats: 2, Reproduced: 2,
		Violations: []explore.Violation{{Invariant: explore.RunCompletes, Detail: "it ended\nFAILED"}},
	}
	target := explore.Target{Dir: t.TempDir(), Workflow: "w.yaml", Seed: 7}
	if err := target.Write("w", failure); err != nil {
		t.Fatal(err)
	}
	sc, err := fault.LoadScenario(failure.Scenario)
	if err != nil {
		raw, _ := os.ReadFile(failure.Scenario)
		t.Fatalf("the file is not a scenario: %v\n%s", err, raw)
	}
	if len(sc.Faults) != 2 || sc.Seed != 7 || sc.Workflow != "w.yaml" || sc.Assert.RunStatus != "SUCCEEDED" {
		t.Errorf("wrote %+v", sc)
	}
}

// TestAFailureThatCannotBeWrittenNamesNoFile: a path in the report that leads
// nowhere would be worse than none.
func TestAFailureThatCannotBeWrittenNamesNoFile(t *testing.T) {
	occupied := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(occupied, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	failure := &explore.Failure{Faults: []fault.Fault{
		explore.Point{Task: "charge", Attempt: 1, Kind: explore.BeforeAck}.Fault(),
	}}
	target := explore.Target{Dir: occupied, Command: func(p string) string { return "run " + p }}
	if err := target.Write("w", failure); err == nil {
		t.Fatal("writing below a file succeeded")
	}
	if failure.Scenario != "" || failure.Command != "" {
		t.Errorf("it names %q and %q", failure.Scenario, failure.Command)
	}
}
