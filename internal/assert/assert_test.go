package assert_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/assert"
	"github.com/alexou8/relab/internal/effect"
	"github.com/alexou8/relab/internal/event"
	"github.com/alexou8/relab/internal/fault"
	"github.com/alexou8/relab/internal/replay"
)

func ptr[T any](v T) *T { return &v }

func recoveredState() *replay.RunState {
	return &replay.RunState{
		RunID:  uuid.New(),
		Status: replay.StatusSucceeded,
		Tasks: map[string]*replay.TaskState{
			"import":  {Name: "import", Status: replay.TaskSucceeded, Attempts: 1},
			"analyze": {Name: "analyze", Status: replay.TaskSucceeded, Attempts: 2, Requeues: 1},
		},
		Faults:         []replay.FaultState{{Type: "worker-crash", Point: "after-task-start"}},
		SkippedEffects: []replay.SkippedEffect{{Key: "k", Task: "analyze"}},
	}
}

func scenario(a fault.Assertions) *fault.Scenario {
	return &fault.Scenario{Name: "crash", Seed: 42, Assert: a}
}

func TestEvaluatePasses(t *testing.T) {
	report := assert.Evaluate(scenario(fault.Assertions{
		RunStatus:         replay.StatusSucceeded,
		LostTasks:         ptr(0),
		DuplicateEffects:  ptr(0),
		MaxRetriesPerTask: ptr(2),
		FaultsInjected:    ptr(1),
	}), recoveredState(), nil, effect.Summary{})

	if !report.Passed {
		t.Fatalf("assertions failed: %v", report.Failures())
	}
	if report.FinalState != replay.StatusSucceeded {
		t.Fatalf("final state is %q", report.FinalState)
	}
	if report.SkippedEffects != 1 {
		t.Fatalf("skipped effects is %d, want 1", report.SkippedEffects)
	}
}

func TestEvaluateFailsOnTerminalState(t *testing.T) {
	state := recoveredState()
	state.Status = replay.StatusFailed

	report := assert.Evaluate(scenario(fault.Assertions{RunStatus: replay.StatusSucceeded}),
		state, nil, effect.Summary{})
	if report.Passed {
		t.Fatal("a failed run passed a run_status: SUCCEEDED assertion")
	}
	failures := report.Failures()
	if len(failures) != 1 || failures[0].Name != "run_status" {
		t.Fatalf("failures are %+v, want just run_status", failures)
	}
}

func TestEvaluateFailsOnLostTasks(t *testing.T) {
	state := recoveredState()
	state.Tasks["analyze"].Status = replay.TaskDead

	report := assert.Evaluate(scenario(fault.Assertions{LostTasks: ptr(0)}), state, nil, effect.Summary{})
	if report.Passed {
		t.Fatal("a run with a dead task passed lost_tasks: 0")
	}
	if report.LostTasks != 1 {
		t.Fatalf("LostTasks is %d, want 1", report.LostTasks)
	}
}

func TestEvaluateFailsOnDuplicateEffects(t *testing.T) {
	report := assert.Evaluate(scenario(fault.Assertions{DuplicateEffects: ptr(0)}),
		recoveredState(), nil, effect.Summary{Executions: 3, Duplicates: 2})
	if report.Passed {
		t.Fatal("two duplicate effects passed duplicate_effects: 0")
	}
	if report.DuplicateEffects != 2 {
		t.Fatalf("DuplicateEffects is %d, want 2", report.DuplicateEffects)
	}
}

// TestFaultsInjectedGuardsAgainstAVacuousPass is the assertion that stops a
// scenario passing because nothing happened.
func TestEvaluateFaultsInjectedGuardsAgainstAVacuousPass(t *testing.T) {
	state := recoveredState()
	state.Faults = nil // the fault never fired

	report := assert.Evaluate(scenario(fault.Assertions{
		RunStatus:      replay.StatusSucceeded,
		LostTasks:      ptr(0),
		FaultsInjected: ptr(1),
	}), state, nil, effect.Summary{})

	if report.Passed {
		t.Fatal("a run in which no fault fired passed a scenario asserting one did; a green " +
			"test that never ran is worse than a red one")
	}
	failures := report.Failures()
	if len(failures) != 1 || failures[0].Name != "faults_injected" {
		t.Fatalf("failures are %+v, want just faults_injected", failures)
	}
}

func TestEvaluateMinRetriesCatchesAFaultThatDidNothing(t *testing.T) {
	state := recoveredState()
	state.Tasks["analyze"].Retries = 0

	report := assert.Evaluate(scenario(fault.Assertions{MinRetriesPerTask: ptr(1)}), state, nil, effect.Summary{})
	if report.Passed {
		t.Fatal("a run with no retries passed min_retries_per_task: 1")
	}
}

func TestRecoveryTimeMeasuresFromTheFirstTrouble(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	at := func(offset time.Duration, typ event.Type) event.Event {
		return event.Event{Type: typ, OccurredAt: base.Add(offset)}
	}
	events := []event.Event{
		at(0, event.RunCreated),
		at(1*time.Second, event.TaskStarted),
		at(2*time.Second, event.TaskLeaseExpired), // trouble starts here
		at(3*time.Second, event.TaskRequeued),
		at(5*time.Second, event.RunSucceeded),
	}
	if got, want := assert.RecoveryTime(events), 3*time.Second; got != want {
		t.Fatalf("RecoveryTime is %s, want %s (first lease expiry to completion)", got, want)
	}
}

func TestRecoveryTimeIsZeroWhenNothingWentWrong(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	events := []event.Event{
		{Type: event.RunCreated, OccurredAt: base},
		{Type: event.TaskSucceeded, OccurredAt: base.Add(time.Second)},
		{Type: event.RunSucceeded, OccurredAt: base.Add(2 * time.Second)},
	}
	if got := assert.RecoveryTime(events); got != 0 {
		t.Fatalf("RecoveryTime is %s for a run that never went wrong, want 0", got)
	}
}

func TestHumanOutputIsTheDocumentedFormat(t *testing.T) {
	report := assert.Evaluate(scenario(fault.Assertions{RunStatus: replay.StatusSucceeded}),
		recoveredState(), nil, effect.Summary{})
	out := report.Human()

	if !strings.HasPrefix(out, "PASS crash\n") {
		t.Fatalf("output starts %q, want a PASS line naming the scenario", strings.SplitN(out, "\n", 2)[0])
	}
	for _, field := range []string{
		"recovery time", "retries", "lost tasks", "duplicate effects", "final state",
	} {
		if !strings.Contains(out, field) {
			t.Errorf("output is missing %q:\n%s", field, out)
		}
	}
}

func TestHumanOutputExplainsFailures(t *testing.T) {
	state := recoveredState()
	state.Status = replay.StatusFailed
	report := assert.Evaluate(scenario(fault.Assertions{RunStatus: replay.StatusSucceeded}),
		state, nil, effect.Summary{})

	out := report.Human()
	if !strings.HasPrefix(out, "FAIL crash\n") {
		t.Fatalf("output does not start with FAIL:\n%s", out)
	}
	if !strings.Contains(out, "run_status: expected SUCCEEDED, got FAILED") {
		t.Fatalf("output does not explain the failure:\n%s", out)
	}
}

func TestNoAssertionsMeansNothingToFail(t *testing.T) {
	// A scenario with an empty assert block passes. That is correct — it
	// asserts nothing — and is why the corpus's baseline scenario asserts
	// explicitly rather than relying on defaults.
	report := assert.Evaluate(scenario(fault.Assertions{}), recoveredState(), nil, effect.Summary{})
	if !report.Passed || len(report.Results) != 0 {
		t.Fatalf("an empty assert block produced %+v", report.Results)
	}
}

// A scenario may declare that an assertion must fail: the control in the
// two-outcome experiment is only evidence if the duplicate is actually caught.
// Declaring it never turns a failure into a pass, and an assertion that holds
// when it was declared to fail is itself a failure.
func TestEvaluateExpectedFailures(t *testing.T) {
	for _, c := range []struct {
		name       string
		duplicates int
		lost       bool
		asDeclared bool
		failures   []string
	}{
		{"the declared assertion fails", 1, false, true, []string{"duplicate_effects"}},
		{"the declared assertion holds", 0, false, false, []string{"expected_failures"}},
		{"another assertion fails as well", 1, true, false,
			[]string{"duplicate_effects", "expected_failures", "lost_tasks"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			state := recoveredState()
			if c.lost {
				state.Tasks["analyze"].Status = replay.TaskDead
			}
			sc := scenario(fault.Assertions{DuplicateEffects: ptr(0), LostTasks: ptr(0)})
			sc.ExpectFailures = []string{"duplicate_effects"}

			report := assert.Evaluate(sc, state, nil, effect.Summary{Duplicates: c.duplicates})
			if report.Passed {
				t.Fatal("a scenario declaring an expected failure passed: an expected failure " +
					"must never be reported as success")
			}
			if report.FailedAsDeclared != c.asDeclared {
				t.Errorf("FailedAsDeclared is %v, want %v", report.FailedAsDeclared, c.asDeclared)
			}
			var names []string
			for _, f := range report.Failures() {
				names = append(names, f.Name)
			}
			if !slices.Equal(names, c.failures) {
				t.Errorf("failed assertions are %v, want %v", names, c.failures)
			}
		})
	}
}

// TestAScenarioWhoseFaultNeverFiredFails: a run in which nothing went wrong
// recovers perfectly, and used to be reported as evidence that recovery works.
func TestAScenarioWhoseFaultNeverFiredFails(t *testing.T) {
	sc := scenario(fault.Assertions{RunStatus: replay.StatusSucceeded})
	sc.Faults = []fault.Fault{{
		Type: fault.WorkerCrash, At: fault.AfterTaskStart,
		Target: fault.Target{Task: "analyze", Attempt: 1},
	}}
	fired := replay.FaultState{
		Type: "worker-crash", Point: "after-task-start", Task: "analyze", Rule: 1, Attempt: 1,
	}
	wrongTask, wrongAttempt := fired, fired
	wrongTask.Task, wrongAttempt.Attempt = "import", 2

	for _, tc := range []struct {
		name   string
		faults []replay.FaultState
		pass   bool
	}{
		{"it fired where it was aimed", []replay.FaultState{fired}, true},
		{"nothing fired", nil, false},
		{"it fired on another task", []replay.FaultState{wrongTask}, false},
		{"it fired on another attempt", []replay.FaultState{wrongAttempt}, false},
	} {
		state := recoveredState()
		state.Faults = tc.faults
		if got := assert.Evaluate(sc, state, nil, effect.Summary{}); got.Passed != tc.pass {
			t.Errorf("%s: passed=%v, want %v: %+v", tc.name, got.Passed, tc.pass, got.Results)
		}
	}

	sc.Faults[0].Optional = true
	state := recoveredState()
	state.Faults = nil
	if got := assert.Evaluate(sc, state, nil, effect.Summary{}); !got.Passed {
		t.Errorf("an optional fault was required: %+v", got.Failures())
	}
}

func TestTheReportNamesTheSeedTheRunUsed(t *testing.T) {
	state := recoveredState()
	state.Seed = 777
	report := assert.Evaluate(scenario(fault.Assertions{}), state, nil, effect.Summary{})
	if report.Seed != 777 || !strings.Contains(report.Human(), "777") {
		t.Fatalf("the run used seed 777 and the report says %d:\n%s", report.Seed, report.Human())
	}
}

func TestAnUnsoundJournalFailsWhateverIsAsserted(t *testing.T) {
	audit := &replay.Report{Divergences: []replay.Divergence{{Seq: 4, Category: replay.CategoryIllegalTransition}}}
	report := assert.EvaluateAudited(scenario(fault.Assertions{RunStatus: replay.StatusSucceeded}),
		recoveredState(), nil, effect.Summary{}, audit)
	if report.Passed || report.Failures()[0].Name != "journal_audit" {
		t.Fatalf("a journal that does not audit passed: %+v", report.Results)
	}
}
