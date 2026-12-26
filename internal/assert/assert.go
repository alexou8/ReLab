// Package assert evaluates a scenario's claims against what a run actually did.
//
// Assertions are answered from the event journal by way of the replay reducer,
// never from a counter the runtime incremented as it went. A metric counts what
// the code that increments it noticed; the journal records what happened. When
// a reliability claim is being made, the difference matters.
//
// duplicate_effects is the exception, because the journal records effects that
// were suppressed and not effects that ran. It is answered from the execution
// rows package effect writes around each one.
package assert

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/alexou8/relab/internal/effect"
	"github.com/alexou8/relab/internal/event"
	"github.com/alexou8/relab/internal/fault"
	"github.com/alexou8/relab/internal/replay"
)

// Result is one assertion's outcome.
type Result struct {
	Name     string `json:"name"`
	Passed   bool   `json:"passed"`
	Expected string `json:"expected"`
	Actual   string `json:"actual"`
	// Detail explains what the assertion is really about, for a reader who did
	// not write the scenario.
	Detail string `json:"detail,omitempty"`
}

// Report is the outcome of evaluating a scenario.
type Report struct {
	Scenario string `json:"scenario"`
	// Seed is the one the run used, which is the scenario's unless --seed
	// replaced it. Passing it back to --seed repeats the run's draws.
	Seed    int64    `json:"seed"`
	RunID   string   `json:"run_id"`
	Passed  bool     `json:"passed"`
	Results []Result `json:"results"`

	// ExpectedFailures is what the scenario declared must fail, and
	// FailedAsDeclared reports that exactly those assertions did. Neither makes
	// Passed true: a scenario with an expected failure never passes, so nothing
	// reading only Passed or the exit code can mistake it for a healthy one.
	ExpectedFailures []string `json:"expected_failures,omitempty"`
	FailedAsDeclared bool     `json:"failed_as_declared,omitempty"`

	// Observed values reported whether or not they were asserted on, because a
	// passing test that shows its numbers is far more useful than one that
	// only says PASS.
	RecoveryTime     time.Duration `json:"-"`
	RecoveryTimeMS   int64         `json:"recovery_time_ms"`
	Retries          int           `json:"retries"`
	LostTasks        int           `json:"lost_tasks"`
	EffectExecutions int           `json:"effect_executions"`
	// UnresolvedEffects is how many of those executions have no recorded
	// outcome because the process died inside them. They are counted as having
	// happened.
	UnresolvedEffects int    `json:"unresolved_effects"`
	DuplicateEffects  int    `json:"duplicate_effects"`
	SkippedEffects    int    `json:"skipped_effects"`
	FaultsInjected    int    `json:"faults_injected"`
	FinalState        string `json:"final_state"`
}

// Evaluate checks a scenario's assertions against a replayed run state.
//
// effects is supplied by the caller rather than derived from the journal: it is
// the measured count of effect executions, which the journal does not carry.
func Evaluate(scenario *fault.Scenario, state *replay.RunState, events []event.Event,
	effects effect.Summary) *Report {
	return EvaluateAudited(scenario, state, events, effects, nil)
}

// EvaluateAudited is Evaluate with the journal's own audit held to as well. An
// assertion answered from a history that could not have happened means nothing,
// so an unsound journal fails the scenario whatever it asserts.
func EvaluateAudited(scenario *fault.Scenario, state *replay.RunState, events []event.Event,
	effects effect.Summary, audit *replay.Report) *Report {
	report := &Report{
		Scenario:          scenario.Name,
		Seed:              state.Seed,
		RunID:             state.RunID.String(),
		Retries:           state.MaxRetries(),
		LostTasks:         state.LostTasks(),
		EffectExecutions:  effects.Executions,
		UnresolvedEffects: effects.Unresolved,
		DuplicateEffects:  effects.Duplicates,
		ExpectedFailures:  scenario.ExpectFailures,
		SkippedEffects:    len(state.SkippedEffects),
		FaultsInjected:    len(state.Faults),
		FinalState:        state.Status,
	}
	report.RecoveryTime = RecoveryTime(events)
	report.RecoveryTimeMS = report.RecoveryTime.Milliseconds()

	a := scenario.Assert

	if a.RunStatus != "" {
		report.check("run_status", state.Status == a.RunStatus, a.RunStatus, state.Status,
			"the run must reach this terminal state despite the injected faults")
	}
	if a.LostTasks != nil {
		report.check("lost_tasks", state.LostTasks() <= *a.LostTasks,
			fmt.Sprintf("at most %d", *a.LostTasks), fmt.Sprint(state.LostTasks()),
			"a lost task is work the system accepted and never completed")
	}
	if a.DuplicateEffects != nil {
		report.check("duplicate_effects", effects.Duplicates <= *a.DuplicateEffects,
			fmt.Sprintf("at most %d", *a.DuplicateEffects), fmt.Sprint(effects.Duplicates),
			"the same external effect was performed more than once")
	}
	if a.MaxRecoveryTimeMS != nil {
		report.check("max_recovery_time_ms", report.RecoveryTimeMS <= *a.MaxRecoveryTimeMS,
			fmt.Sprintf("at most %dms", *a.MaxRecoveryTimeMS),
			fmt.Sprintf("%dms", report.RecoveryTimeMS),
			"time from the first lease expiry to the run completing")
	}
	if a.MaxRetriesPerTask != nil {
		report.check("max_retries_per_task", state.MaxRetries() <= *a.MaxRetriesPerTask,
			fmt.Sprintf("at most %d", *a.MaxRetriesPerTask), fmt.Sprint(state.MaxRetries()),
			"more retries than this means recovery is thrashing rather than working")
	}
	if a.MinRetriesPerTask != nil {
		report.check("min_retries_per_task", state.MaxRetries() >= *a.MinRetriesPerTask,
			fmt.Sprintf("at least %d", *a.MinRetriesPerTask), fmt.Sprint(state.MaxRetries()),
			"fewer retries than this means the fault never actually caused a failure")
	}
	if a.FaultsInjected != nil {
		report.check("faults_injected", len(state.Faults) == *a.FaultsInjected,
			fmt.Sprint(*a.FaultsInjected), fmt.Sprint(len(state.Faults)),
			"a scenario that injects no fault proves nothing, however green it is")
	}

	report.requireFaults(scenario, state)
	if audit != nil {
		actual := "no findings"
		if !audit.Match() {
			actual = fmt.Sprintf("%d findings, first: %s", len(audit.Divergences), audit.Divergences[0])
		}
		report.check("journal_audit", audit.Match(), "a possible history that agrees with the state tables",
			actual, "`relab replay` lists every finding")
	}

	if len(scenario.ExpectFailures) > 0 {
		failed := make([]string, 0, len(report.Results))
		for _, r := range report.Failures() {
			failed = append(failed, r.Name)
		}
		declared := slices.Sorted(slices.Values(scenario.ExpectFailures))
		report.FailedAsDeclared = slices.Equal(failed, declared)
		report.check("expected_failures", report.FailedAsDeclared,
			strings.Join(declared, ", "), orNone(failed),
			"the scenario declares which assertions must fail; if they hold, it no longer "+
				"demonstrates what it exists to demonstrate")
	}

	report.Passed = len(report.Failures()) == 0
	return report
}

// FailLate records that the run had not finished within its time limit. That is
// not something a scenario can declare, so nothing about the failure is as
// declared any more.
func (r *Report) FailLate(limit time.Duration) {
	r.check("time_limit", false, "finished within "+limit.String(), "it had not", "")
	r.Passed, r.FailedAsDeclared = false, false
}

func orNone(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

// Fired reports whether a journal records a fault where the scenario aimed it.
// rule is its position in the scenario, counting from 1.
func Fired(f fault.Fault, rule int, recorded []replay.FaultState) bool {
	return slices.ContainsFunc(recorded, func(got replay.FaultState) bool {
		return f.FiredAt(rule, fault.Firing{
			Rule: got.Rule, Type: fault.Type(got.Type), Point: fault.Point(got.Point),
			TaskName: got.Task, Attempt: got.Attempt, Effect: got.Effect,
		})
	})
}

// requireFaults checks that every fault the scenario schedules was recorded, at
// the point, task and attempt it names.
//
// It is not something a scenario opts into. faults_injected counts firings, so
// a fault that hit the wrong task satisfies it, and both shipped crash scenarios
// used to pass without asserting even that: a run in which nothing went wrong
// recovers perfectly.
func (r *Report) requireFaults(scenario *fault.Scenario, state *replay.RunState) {
	var required int
	var missing []string
	for i, f := range scenario.Faults {
		if !f.Required() {
			continue
		}
		required++
		if !Fired(f, i+1, state.Faults) {
			missing = append(missing, fmt.Sprintf("fault %d (%s) never fired", i+1, f))
		}
	}
	if required == 0 {
		return
	}
	actual := "every one fired"
	if len(missing) > 0 {
		actual = strings.Join(missing, "; ")
	}
	r.check("required_faults", len(missing) == 0,
		fmt.Sprintf("all %d scheduled faults recorded where they were aimed", required), actual,
		"a run whose fault never happened has not been tested; mark a fault `optional: true` "+
			"if not firing is acceptable")
}

func (r *Report) check(name string, passed bool, expected, actual, detail string) {
	r.Results = append(r.Results, Result{
		Name: name, Passed: passed, Expected: expected, Actual: actual, Detail: detail,
	})
}

// RecoveryTime measures from the first sign that something went wrong to the
// run completing.
//
// "Something went wrong" means the first lease expiry, injected fault or task
// failure — not the first retry, which is already the recovery. A run that
// never went wrong has no recovery time, and reports zero.
func RecoveryTime(events []event.Event) time.Duration {
	var firstTrouble, completed time.Time
	for _, e := range events {
		switch e.Type {
		case event.TaskLeaseExpired, event.FaultInjected, event.TaskFailed, event.WorkerLost:
			if firstTrouble.IsZero() {
				firstTrouble = e.OccurredAt
			}
		case event.RunSucceeded, event.RunFailed, event.RunCancelled:
			completed = e.OccurredAt
		}
	}
	if firstTrouble.IsZero() || completed.IsZero() || completed.Before(firstTrouble) {
		return 0
	}
	return completed.Sub(firstTrouble)
}

// Human renders the report in the documented format.
func (r *Report) Human() string {
	var b strings.Builder
	verdict := "FAIL"
	if r.Passed {
		verdict = "PASS"
	}
	fmt.Fprintf(&b, "%s %s\n", verdict, r.Scenario)
	fmt.Fprintf(&b, "  seed               %d\n", r.Seed)
	if r.FailedAsDeclared {
		fmt.Fprintf(&b, "  this scenario declares that %s must fail, and it did\n",
			strings.Join(r.ExpectedFailures, ", "))
	}
	fmt.Fprintf(&b, "  recovery time      %s\n", r.RecoveryTime.Round(10*time.Millisecond))
	fmt.Fprintf(&b, "  retries            %d\n", r.Retries)
	fmt.Fprintf(&b, "  lost tasks         %d\n", r.LostTasks)
	fmt.Fprintf(&b, "  effects performed  %d", r.EffectExecutions)
	if r.UnresolvedEffects > 0 {
		fmt.Fprintf(&b, " (%d with no recorded outcome, counted as performed)", r.UnresolvedEffects)
	}
	b.WriteString("\n")
	fmt.Fprintf(&b, "  duplicate effects  %d\n", r.DuplicateEffects)
	fmt.Fprintf(&b, "  faults injected    %d\n", r.FaultsInjected)
	fmt.Fprintf(&b, "  final state        %s\n", r.FinalState)

	failures := r.Failures()
	if len(failures) > 0 {
		b.WriteString("\n")
		for _, f := range failures {
			fmt.Fprintf(&b, "  %s: expected %s, got %s\n", f.Name, f.Expected, f.Actual)
			if f.Detail != "" {
				fmt.Fprintf(&b, "    %s\n", f.Detail)
			}
		}
	}
	return b.String()
}

// Failures returns the assertions that did not hold.
func (r *Report) Failures() []Result {
	var out []Result
	for _, res := range r.Results {
		if !res.Passed {
			out = append(out, res)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
