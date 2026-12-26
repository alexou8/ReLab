package fault

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/alexou8/relab/internal/workflow"
)

// This file is what stands between a scenario that parses and one that means
// something for a particular workflow. Every check here exists because its
// absence let a scenario run to a green result without its fault happening.

// ValidateFor checks a scenario against the workflow it is about to run on.
//
// It is separate from parsing because a scenario file does not carry its
// workflow's definition. Every command that runs a scenario calls it before it
// creates a run.
func (s *Scenario) ValidateFor(def *workflow.Definition) error {
	var problems []string
	for i, f := range s.Faults {
		if problem := f.problemFor(def); problem != "" {
			problems = append(problems, fmt.Sprintf("fault %d: %s", i+1, problem))
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("fault: scenario %q does not fit workflow %s:\n  - %s",
			s.Name, def.Name, strings.Join(problems, "\n  - "))
	}
	return nil
}

func (f Fault) problemFor(def *workflow.Definition) string {
	if f.Target.Workflow != "" && f.Target.Workflow != def.Name {
		return fmt.Sprintf("it targets workflow %q", f.Target.Workflow)
	}

	names := make([]string, 0, len(def.Steps))
	limit := 0
	for _, step := range def.Steps {
		names = append(names, step.Name)
		limit = max(limit, def.RetryFor(step.Name).MaxAttempts)
	}
	who := "any task"
	if f.Target.Task != "" {
		if !slices.Contains(names, f.Target.Task) {
			return fmt.Sprintf("the workflow has no task %q (it has %s)",
				f.Target.Task, strings.Join(names, ", "))
		}
		who = f.Target.Task
		limit = def.RetryFor(f.Target.Task).MaxAttempts
		if f.At == AfterTaskFinish && len(def.Dependents(f.Target.Task)) == 0 {
			// Completing the last task closes the run, and a closed journal
			// refuses the record of the fault.
			return fmt.Sprintf("nothing depends on %s, so the run may already be closed at %s; use %s",
				f.Target.Task, AfterTaskFinish, BeforeTaskAck)
		}
	}
	if f.Target.Attempt > limit {
		return fmt.Sprintf("it targets attempt %d, and %s has at most %d attempts",
			f.Target.Attempt, who, limit)
	}
	return ""
}

// checkParams rejects a parameter the fault type does not read. The defaults
// would otherwise apply in silence, and the scenario would be testing something
// other than what it says.
func (f Fault) checkParams() error {
	reads := map[Type]string{Latency: "duration", HTTPError: "status"}[f.Type]
	for name := range f.Params {
		if name != reads {
			return fmt.Errorf("%s: unknown parameter %q", f.Type, name)
		}
	}
	switch f.Type {
	case Latency:
		d, err := paramDuration(f.Params, "duration", time.Second)
		if err != nil {
			return err
		}
		if d <= 0 {
			return fmt.Errorf("latency: duration must be positive, got %s", d)
		}
	case HTTPError:
		if _, err := paramInt(f.Params, "status", 503); err != nil {
			return err
		}
	}
	return nil
}

// Required reports whether the fault must be seen to fire. A probability-driven
// one need not be: not firing is one of its outcomes.
func (f Fault) Required() bool { return f.At != "" && !f.Optional }

// FiredAt reports whether a recorded firing is this fault, at the point, task,
// attempt and effect it names. rule is the fault's position in its scenario,
// counting from 1.
func (f Fault) FiredAt(rule int, got Firing) bool {
	return got.Rule == rule && got.Type == f.Type && got.Point == f.At &&
		f.Target.selects(got.TaskName, got.Attempt, got.Effect)
}

// String describes a fault the way a person would say it.
func (f Fault) String() string {
	var b strings.Builder
	b.WriteString(string(f.Type))
	if f.Target.Task != "" {
		b.WriteString(" on " + f.Target.Task)
	}
	if f.Target.Attempt != 0 {
		fmt.Fprintf(&b, " attempt %d", f.Target.Attempt)
	}
	if f.At != "" {
		b.WriteString(" at " + string(f.At))
	} else {
		fmt.Fprintf(&b, " with probability %v", f.Probability)
	}
	if f.Target.Effect != "" {
		b.WriteString(" of " + f.Target.Effect)
	}
	return b.String()
}

// Build validates a scenario assembled in code and gives it the hash the same
// scenario read from a file would have.
func Build(s Scenario) (*Scenario, error) {
	raw, err := s.YAML()
	if err != nil {
		return nil, err
	}
	return ParseScenario(raw)
}

// YAML renders the scenario in canonical form. Parsing the result gives back a
// scenario with the same hash.
func (s *Scenario) YAML() ([]byte, error) {
	raw, err := yaml.Marshal(s)
	if err != nil {
		return nil, fmt.Errorf("fault: render scenario %q: %w", s.Name, err)
	}
	return raw, nil
}
