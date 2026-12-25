package fault

import (
	"fmt"
	"slices"
)

// names returns the assertions that are set, by their YAML names.
func (a Assertions) names() map[string]bool {
	return map[string]bool{
		"run_status":           a.RunStatus != "",
		"lost_tasks":           a.LostTasks != nil,
		"duplicate_effects":    a.DuplicateEffects != nil,
		"max_recovery_time_ms": a.MaxRecoveryTimeMS != nil,
		"max_retries_per_task": a.MaxRetriesPerTask != nil,
		"min_retries_per_task": a.MinRetriesPerTask != nil,
		"faults_injected":      a.FaultsInjected != nil,
	}
}

// expectProblems validates expect_failures. A name the scenario never asserts
// could not fail, and the control would be waiting for an outcome that cannot
// arrive.
func (s *Scenario) expectProblems() []string {
	var problems []string
	asserted := s.Assert.names()
	for i, name := range s.ExpectFailures {
		if !asserted[name] {
			problems = append(problems, fmt.Sprintf(
				"expect_failures: %q is not an assertion this scenario makes, so it cannot fail", name))
		}
		if slices.Contains(s.ExpectFailures[:i], name) {
			problems = append(problems, fmt.Sprintf("expect_failures: %q is listed twice", name))
		}
	}
	return problems
}
