package explore

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/alexou8/relab/internal/assert"
	"github.com/alexou8/relab/internal/effect"
	"github.com/alexou8/relab/internal/engine"
	"github.com/alexou8/relab/internal/event"
	"github.com/alexou8/relab/internal/fault"
	"github.com/alexou8/relab/internal/lab"
	"github.com/alexou8/relab/internal/replay"
	"github.com/alexou8/relab/internal/workflow"
)

// LabRunner is the Runner that starts real worker processes.
type LabRunner struct {
	Lab        *lab.Lab
	Workflow   engine.Workflow
	Definition *workflow.Definition
	Seed       int64
	// Workers is how many processes each run gets. With one, the run waits for
	// it to be restarted after a crash; with two, the other takes over.
	Workers int
	// Timeout is how long a run may take before it counts as not completing.
	Timeout time.Duration
}

// Run performs one run with the given faults.
func (r *LabRunner) Run(ctx context.Context, faults []fault.Fault) (*Trial, error) {
	scenario, err := scenarioFor("explore-"+r.Definition.Name, r.Seed, faults)
	if err != nil {
		return nil, err
	}
	out, err := r.Lab.Run(ctx, lab.Experiment{
		Workflow: r.Workflow, Definition: r.Definition, Scenario: scenario,
		Workers: r.Workers, Timeout: r.Timeout, CorrelationID: "explore",
	})
	var gap *event.ErrGap
	if errors.As(err, &gap) {
		// The journal could not even be read to be audited. That is a finding.
		return &Trial{
			RunID:      gap.RunID.String(),
			Violations: []Violation{{Invariant: JournalSound, Subject: "gap", Detail: gap.Error()}},
		}, nil
	}
	if err != nil {
		return nil, err
	}
	return r.trial(out, faults), nil
}

func (r *LabRunner) trial(out *lab.Outcome, faults []fault.Fault) *Trial {
	t := &Trial{RunID: out.RunID.String(), Repeated: map[EffectID][]Execution{}}
	for i, f := range faults {
		t.Fired = append(t.Fired, assert.Fired(f, i+1, out.State.Faults))
	}
	add := func(invariant, subject, format string, args ...any) {
		t.Violations = append(t.Violations, Violation{
			Invariant: invariant, Subject: subject, Detail: fmt.Sprintf(format, args...),
		})
	}
	switch {
	case out.TimedOut:
		// Running out of time over one task is not the same failure as running
		// out of it over another.
		waiting := strings.Join(out.Unfinished, ", ")
		add(RunCompletes, "time limit: "+waiting, "not finished after %s, waiting for %s; it was %s when its workers had stopped",
			r.Timeout, cmp.Or(waiting, "its last record"), out.State.Status)
	case out.State.Status != replay.StatusSucceeded:
		reason, subject := out.State.FailureReason, out.State.Status
		for _, step := range r.Definition.Steps {
			// What the handler said is where looking for the cause begins.
			if task := out.State.Tasks[step.Name]; task != nil && task.Error != "" {
				reason += fmt.Sprintf("; %s said: %s", step.Name, task.Error)
				subject += " " + step.Name
			}
		}
		add(RunCompletes, subject, "the run ended %s: %s", out.State.Status, reason)
	}
	if lost := out.State.LostTasks(); lost > 0 && !out.TimedOut {
		var names []string
		for _, step := range r.Definition.Steps {
			if task := out.State.Tasks[step.Name]; task != nil && task.Status == replay.TaskDead {
				names = append(names, step.Name)
			}
		}
		slices.Sort(names)
		subject := strings.Join(names, ", ")
		add(NoLostTasks, subject, "%d tasks were accepted and never completed: %s", lost, subject)
	}

	performed := map[EffectID][]Execution{}
	var order []EffectID
	byAttempt := map[string]map[int][]Effect{}
	for _, e := range out.Effects {
		if e.Status == effect.Failed {
			continue
		}
		id := EffectID{e.TaskName, effect.Op(e.RunID, e.TaskName, e.EffectKey)}
		if e.Status != effect.Deduplicated {
			if performed[id] == nil {
				order = append(order, id)
			}
			performed[id] = append(performed[id], Execution{e.Attempt, e.Protected})
		}
		if byAttempt[e.TaskName] == nil {
			byAttempt[e.TaskName] = map[int][]Effect{}
		}
		seen := byAttempt[e.TaskName][e.Attempt]
		if one := (Effect{Op: id.Op, Protected: e.Protected}); !slices.Contains(seen, one) {
			byAttempt[e.TaskName][e.Attempt] = append(seen, one)
		}
	}
	for _, id := range order {
		if n := len(performed[id]); n > 1 {
			t.Repeated[id] = performed[id]
			attempts := make([]int, 0, n)
			for _, e := range performed[id] {
				attempts = append(attempts, e.Attempt)
			}
			add(NoDuplicateEffects, id.Task+"/"+id.Op, "%s of %s happened %d times, in attempts %v", id.Op, id.Task, n, attempts)
		}
	}
	if !out.Audit.Match() {
		first := out.Audit.Divergences[0]
		add(JournalSound, string(first.Category)+" "+first.Subject, "%s", first)
	}
	for _, res := range out.Report.Results {
		if res.Name == "required_faults" && !res.Passed {
			t.Missed = res.Actual
		}
	}
	// In definition order, so the matrix reads like the workflow file.
	for _, step := range r.Definition.Steps {
		if task, ok := out.State.Tasks[step.Name]; ok {
			for n := 1; n <= task.Attempts; n++ {
				t.Attempts = append(t.Attempts, Attempt{
					Task: step.Name, Number: n, Effects: byAttempt[step.Name][n],
				})
			}
		}
	}
	return t
}
