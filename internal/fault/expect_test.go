package fault_test

import (
	"testing"

	"github.com/alexou8/relab/internal/fault"
)

// An expected failure that names something the scenario never asserts could not
// fail, so the control would be waiting for an outcome that cannot arrive.
func TestExpectFailuresMustNameAnAssertionTheScenarioMakes(t *testing.T) {
	const base = "name: control\nseed: 1\nassert: {duplicate_effects: 0}\nexpect_failures: "
	if _, err := fault.ParseScenario([]byte(base + "[duplicate_effects]\n")); err != nil {
		t.Errorf("a declared failure of an assertion the scenario makes was refused: %v", err)
	}
	for _, list := range []string{"[lost_tasks]", "[no_such_assertion]", "[duplicate_effects, duplicate_effects]"} {
		if _, err := fault.ParseScenario([]byte(base + list + "\n")); err == nil {
			t.Errorf("expect_failures: %s was accepted", list)
		}
	}
}
