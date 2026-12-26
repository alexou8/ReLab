package explore_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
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
	// executions, if given, are those of the effect that is repeated. Otherwise
	// attempts 1 and 2 performed it the way the first did.
	executions []explore.Execution
	// executed, if given, decides that by the run.
	executed func(faults []fault.Fault, call int) []explore.Execution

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
	// "unfired" in front of an answer: it happened, and none of the faults did.
	broken, unfired := strings.CutPrefix(f.breaks(faults, call), "unfired ")
	for i := range faults {
		t.Fired = append(t.Fired, !unfired)
		if unfired {
			t.Missed = fmt.Sprintf("fault %d never fired", i+1)
		}
	}
	switch {
	case broken == "error":
		return nil, errors.New("no database")
	case broken == "missed":
		t.Missed = "fault 1 never fired"
	case broken != "":
		// "invariant/subject" breaks an invariant for one thing in particular.
		invariant, subject, _ := strings.Cut(broken, "/")
		t.Violations = []explore.Violation{{
			Invariant: invariant, Subject: subject, Detail: fmt.Sprintf("it broke in run %d", call),
		}}
		broken = invariant
		if broken == explore.NoDuplicateEffects {
			executions := f.executions
			if f.executed != nil {
				executions = f.executed(faults, call)
			}
			if executions == nil {
				protected := f.attempts[1].Effects[0].Protected
				executions = []explore.Execution{{Attempt: 1, Protected: protected}, {Attempt: 2, Protected: protected}}
			}
			t.Repeated = map[explore.EffectID][]explore.Execution{{Task: "charge", Op: "pay"}: executions}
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

// pairsOf lists every pair, and checks the count given for them.
func pairsOf(t *testing.T, survivors []explore.Point, attempts int) [][]explore.Point {
	t.Helper()
	pairs, possible := explore.PairsOf(survivors, func(string) int { return attempts }, math.MaxInt)
	if len(pairs) != possible {
		t.Errorf("%d pairs listed and %d counted", len(pairs), possible)
	}
	return pairs
}

func TestALimitedListOfPairsIsTheStartOfTheWholeOne(t *testing.T) {
	survivors := explore.PointsOf(threeSteps(true))
	all := pairsOf(t, survivors, 3)
	for limit := range len(all) {
		some, possible := explore.PairsOf(survivors, func(string) int { return 3 }, limit)
		if len(some) != limit || possible != len(all) || fmt.Sprint(some) != fmt.Sprint(all[:limit]) {
			t.Fatalf("limit %d gave %d of %d pairs, not the first of the %d", limit, len(some), possible, len(all))
		}
	}
	if some, _ := explore.PairsOf(survivors, func(string) int { return 3 }, -1); len(some) != 0 {
		t.Errorf("a budget already spent bought %d pairs", len(some))
	}
}

// TestAPairBudgetIsAppliedBeforeThePairsAreBuilt: five thousand steps make a
// quarter of a billion pairs. Listing them to keep ten took the memory of the
// machine.
func TestAPairBudgetIsAppliedBeforeThePairsAreBuilt(t *testing.T) {
	attempts := make([]explore.Attempt, 0, 5000)
	for i := range 5000 {
		attempts = append(attempts, explore.Attempt{Task: fmt.Sprintf("step-%d", i), Number: 1,
			Effects: []explore.Effect{{Op: "x", Protected: true}}})
	}
	survivors := explore.PointsOf(attempts)
	var pairs [][]explore.Point
	var possible int
	allocated := testing.AllocsPerRun(1, func() {
		pairs, possible = explore.PairsOf(survivors, func(string) int { return 3 }, 10)
	})
	// Five points a step: 25 for each of 5000*4999/2 combinations, and 19
	// recoveries for each step.
	if want := 25*5000*4999/2 + 19*5000; possible != want || len(pairs) != 10 {
		t.Errorf("%d pairs of %d, want 10 of %d", len(pairs), possible, want)
	}
	if allocated > 1e6 {
		t.Errorf("choosing 10 pairs took %.0f allocations", allocated)
	}
}

func TestPairsAreWorthTrying(t *testing.T) {
	survivors := explore.PointsOf(threeSteps(true))
	limit := 2
	pairs := pairsOf(t, survivors, limit)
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
	for _, pair := range pairsOf(t, survivors, limit)[:6] {
		combinations[pair[0].Task+pair[1].Task] = true
	}
	if len(combinations) != 6 {
		t.Errorf("the first 6 pairs cover %d combinations of tasks, want all 6", len(combinations))
	}
	first := fmt.Sprint(pairsOf(t, survivors, 3))
	if again := fmt.Sprint(pairsOf(t, survivors, 3)); again != first {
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

// TestAHazardIsJudgedByWhatTheRunDid: the points come from the clean run, and the
// attempt that recovers from a crash may behave otherwise. The crash at the
// first attempt's record excuses that attempt's execution and no other.
func TestAHazardIsJudgedByWhatTheRunDid(t *testing.T) {
	for name, c := range map[string]struct {
		executions []explore.Execution
		want       explore.Verdict
	}{
		"the window":              {[]explore.Execution{{Attempt: 1, Protected: true}, {Attempt: 2, Protected: true}}, explore.Hazard},
		"retried outside of Do":   {[]explore.Execution{{Attempt: 1, Protected: true}, {Attempt: 2}}, explore.Failed},
		"first outside of Do":     {[]explore.Execution{{Attempt: 1}, {Attempt: 2, Protected: true}}, explore.Failed},
		"repeated once more":      {[]explore.Execution{{Attempt: 1, Protected: true}, {Attempt: 2, Protected: true}, {Attempt: 3, Protected: true}}, explore.Failed},
		"repeated by another one": {[]explore.Execution{{Attempt: 2, Protected: true}, {Attempt: 3, Protected: true}}, explore.Failed},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fake{attempts: threeSteps(true), executions: c.executions, breaks: func(faults []fault.Fault, _ int) string {
				if hits(faults, "charge", 1, fault.AfterEffect) {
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
				if p.Verdict != explore.Passed && p.Verdict != c.want {
					t.Errorf("%v is judged %s, want %s", p.Points, p.Verdict, c.want)
				}
			}
			report := explore.NewReport("w", 1, 1, result)
			if report.Counts["points"][c.want] != 1 {
				t.Errorf("the points came to %v, want one %s", report.Counts["points"], c.want)
			}
		})
	}
}

// TestADuplicateWithoutItsCrashIsNoHazard: the window is an excuse for a crash
// that happened in it. An effect repeated in a run where the crash never came
// was repeated by something else.
func TestADuplicateWithoutItsCrashIsNoHazard(t *testing.T) {
	f := &fake{attempts: threeSteps(true), breaks: func(faults []fault.Fault, _ int) string {
		if hits(faults, "charge", 1, fault.AfterEffect) {
			return "unfired " + explore.NoDuplicateEffects
		}
		return ""
	}}
	opts := options()
	opts.SkipPairs = true
	result, err := explore.Explore(context.Background(), f, opts)
	if err != nil {
		t.Fatal(err)
	}
	report := explore.NewReport("w", 1, 1, result)
	if n := report.Counts["points"][explore.Hazard]; n != 0 || report.ExitCode() != explore.ExitBroken {
		t.Errorf("%d hazards and exit %d, want the duplicate reported as a failure", n, report.ExitCode())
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

// TestAFailureIsNotConfirmedOrReducedToAHazard: the same effect is repeated by a
// retry that goes around the ledger, which is a bug, and by a crash before the
// record, which is not. Only by what was executed can the two be told apart.
func TestAFailureIsNotConfirmedOrReducedToAHazard(t *testing.T) {
	window := []explore.Execution{{Attempt: 1, Protected: true}, {Attempt: 2, Protected: true}}
	bug := []explore.Execution{{Attempt: 1, Protected: true}, {Attempt: 2}}
	crash := fault.Fault{Type: fault.WorkerCrash, At: fault.AfterEffect,
		Target: fault.Target{Task: "charge", Attempt: 1, Effect: "pay"}}
	duplicated := func(faults []fault.Fault, _ int) string {
		if hits(faults, "charge", 1, fault.AfterEffect) {
			return explore.NoDuplicateEffects
		}
		return ""
	}
	t.Run("reduced", func(t *testing.T) {
		f := &fake{attempts: threeSteps(true), breaks: duplicated,
			executed: func(faults []fault.Fault, _ int) []explore.Execution {
				if hits(faults, "import", 1, fault.AfterTaskStart) {
					return bug
				}
				return window
			}}
		failure, _, err := explore.Minimize(context.Background(), f,
			[]fault.Fault{crashAt("import"), crash, crashAt("report")}, options())
		if err != nil {
			t.Fatal(err)
		}
		if len(failure.Faults) != 2 || failure.Verdict != explore.Failed {
			t.Errorf("reduced to %v (%s), want the two that make the bug show", failure.Faults, failure.Verdict)
		}
	})
	t.Run("confirmed", func(t *testing.T) {
		shown := false
		f := &fake{attempts: threeSteps(true), breaks: duplicated,
			executed: func([]fault.Fault, int) []explore.Execution {
				if !shown {
					shown = true
					return bug
				}
				return window
			}}
		opts := options()
		opts.Parallel, opts.SkipPairs = 1, true
		result, err := explore.Explore(context.Background(), f, opts)
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Failures) != 1 || result.Failures[0].Verdict != explore.Unstable || result.Failures[0].Reproduced != 0 {
			t.Errorf("got %+v, want one failure that no repeat confirmed", result.Failures)
		}
	})
	t.Run("a hazard as given", func(t *testing.T) {
		for _, given := range []fault.Target{crash.Target, {Task: "charge"}} {
			crash := crash
			crash.Target = given
			f := &fake{attempts: threeSteps(true), executions: window, breaks: func(faults []fault.Fault, _ int) string {
				if slices.ContainsFunc(faults, func(f fault.Fault) bool { return f.At == fault.AfterEffect }) {
					return explore.NoDuplicateEffects
				}
				return ""
			}}
			failure, _, err := explore.Minimize(context.Background(), f, []fault.Fault{crashAt("import"), crash}, options())
			if err != nil {
				t.Fatal(err)
			}
			if len(failure.Faults) != 1 || failure.Verdict != explore.Hazard {
				t.Errorf("%v: reduced to %v (%s), want the crash alone, and that it is a hazard", given, failure.Faults, failure.Verdict)
			}
		}
	})
}

func crashAt(task string) fault.Fault {
	return fault.Fault{Type: fault.WorkerCrash, At: fault.AfterTaskStart,
		Target: fault.Target{Task: task, Attempt: 1}}
}

// TestMinimizeKeepsTheFailureItWasGiven has two faults that each repeat an
// effect of their own. Dropping one leaves a duplicate, of the same kind and not
// the same: the report used to go on describing the one that was gone.
func TestMinimizeKeepsTheFailureItWasGiven(t *testing.T) {
	f := &fake{attempts: threeSteps(true), breaks: func(faults []fault.Fault, _ int) string {
		if hits(faults, "a", 1, fault.AfterTaskStart) {
			return explore.NoDuplicateEffects + "/a"
		}
		if hits(faults, "b", 1, fault.AfterTaskStart) {
			return explore.NoDuplicateEffects + "/b"
		}
		return ""
	}}
	failure, _, err := explore.Minimize(context.Background(), f,
		[]fault.Fault{crashAt("a"), crashAt("b"), crashAt("c")}, options())
	if err != nil {
		t.Fatal(err)
	}
	if len(failure.Faults) != 1 || failure.Faults[0].Target.Task != "a" {
		t.Fatalf("reduced to %v, want the crash that repeats a's effect", failure.Faults)
	}
	// The first run made had three faults. What is shown has to come from one
	// that had the faults shown with it.
	if v := failure.Violations[0]; v.Detail != "it broke in run "+failure.RunID || failure.RunID == "2" {
		t.Errorf("run %s is cited for %q", failure.RunID, v.Detail)
	}
}

// TestAFaultThatNeverFiredProvesNothing: a scenario aimed at an attempt that
// never happened breaks nothing, and that says nothing about the workflow.
func TestAFaultThatNeverFiredProvesNothing(t *testing.T) {
	never := &fake{attempts: threeSteps(true), breaks: func(faults []fault.Fault, _ int) string {
		if len(faults) > 0 {
			return "missed"
		}
		return ""
	}}
	if failure, _, err := explore.Minimize(context.Background(), never,
		[]fault.Fault{crashAt("a")}, options()); !errors.Is(err, explore.ErrMissed) {
		t.Errorf("minimizing gave %+v, %v, want ErrMissed", failure, err)
	}

	// A repeat in which the fault did not fire is not one that held.
	seen := 0
	f := &fake{attempts: threeSteps(true), breaks: func(faults []fault.Fault, _ int) string {
		if !hits(faults, "import", 1, fault.AfterTaskStart) {
			return ""
		}
		if seen++; seen == 2 {
			return "missed"
		}
		return explore.RunCompletes
	}}
	opts := options()
	opts.Parallel, opts.SkipPairs = 1, true
	result, err := explore.Explore(context.Background(), f, opts)
	if err != nil {
		t.Fatal(err)
	}
	if got := result.Failures[0]; got.Verdict != explore.Failed || got.Repeats != 1 || got.Reproduced != 1 {
		t.Errorf("reported %s, %d of %d repeats, want a failure repeated in the one that counts",
			got.Verdict, got.Reproduced, got.Repeats)
	}
}

// TestFailuresDoNotOverwriteEachOther: the names are made of the faults, and two
// different faults can look the same once they are fit for a file name.
func TestFailuresDoNotOverwriteEachOther(t *testing.T) {
	target := explore.Target{Dir: t.TempDir(), Workflow: "w.yaml", Seed: 7}
	failing := func(effect string) *explore.Failure {
		return &explore.Failure{Verdict: explore.Failed, Faults: []fault.Fault{
			explore.Point{Task: "charge", Attempt: 1, Kind: explore.BeforeRecord, Effect: effect}.Fault(),
		}}
	}
	one, other, again := failing("Pay It"), failing("pay-it"), failing("Pay It")
	long := failing(strings.Repeat("pay ", 100))
	for _, f := range []*explore.Failure{one, other, again, long} {
		if err := target.Write("w", f); err != nil {
			t.Fatal(err)
		}
	}
	written, err := os.ReadFile(one.Scenario)
	if err != nil || one.ScenarioYAML != string(written) {
		t.Errorf("the report has %q for a file that holds %q (%v)", one.ScenarioYAML, written, err)
	}
	if one.Scenario == other.Scenario {
		t.Errorf("two failures were written to %s", one.Scenario)
	}
	if one.Scenario != again.Scenario {
		t.Errorf("one failure has two names, %s and %s", one.Scenario, again.Scenario)
	}
	if n := len(filepath.Base(long.Scenario)); n > 120 {
		t.Errorf("a file name of %d characters", n)
	}
	sc, err := fault.LoadScenario(one.Scenario)
	if err != nil {
		t.Fatal(err)
	}
	if got := sc.Faults[0].Target.Effect; got != "Pay It" {
		t.Errorf("%s is about %q", one.Scenario, got)
	}

	// Kept as a regression test, it may have been given stricter assertions.
	raw, err := os.ReadFile(one.Scenario)
	if err != nil {
		t.Fatal(err)
	}
	// Notes change nothing about what it reproduces, and are the owner's.
	annotated := "# Seen in staging too; ask payments.\n" + string(raw)
	if err := os.WriteFile(one.Scenario, []byte(annotated), 0o600); err != nil {
		t.Fatal(err)
	}
	if again = failing("Pay It"); target.Write("w", again) != nil || again.Scenario != one.Scenario {
		t.Errorf("an annotated scenario was not used: %q", again.Scenario)
	}
	if now, _ := os.ReadFile(one.Scenario); string(now) != annotated {
		t.Error("the notes in a scenario were erased by finding the same failure again")
	}

	edited := strings.Replace(string(raw), "lost_tasks: 0", "lost_tasks: 0\n  max_retries_per_task: 1", 1)
	if edited == string(raw) {
		t.Fatalf("nothing to edit in\n%s", raw)
	}
	if err := os.WriteFile(one.Scenario, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := target.Write("w", failing("Pay It")); err == nil {
		t.Error("an edited scenario was overwritten without a word")
	}
	if now, _ := os.ReadFile(one.Scenario); string(now) != edited {
		t.Error("the edit is gone")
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
