package fault_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/fault"
	"github.com/alexou8/relab/internal/workflow"
)

func parse(t *testing.T, yaml string) *fault.Scenario {
	t.Helper()
	sc, err := fault.ParseScenario([]byte(yaml))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return sc
}

// TestEveryMatchingFaultFires guards against the injector giving up at the first
// fault aimed somewhere else, which left every later fault in the file unfired
// and the scenario passing without it.
func TestEveryMatchingFaultFires(t *testing.T) {
	sc := parse(t, `
name: two
seed: 1
faults:
  - {type: latency, target: {task: other}, at: after-task-start, params: {duration: "1ms"}}
  - {type: latency, target: {task: mine, attempt: 1}, at: after-task-start, params: {duration: "1ms"}}
  - {type: http-error, target: {task: mine, attempt: 1}, at: after-task-start}
assert: {}
`)
	rec := &recorder{}
	inj := fault.NewInjector(sc, uuid.New(), 0, derive, rec.record)
	if err := inj.Point(context.Background(), fault.AfterTaskStart, "mine", 1); !fault.IsInjected(err) {
		t.Fatalf("the third fault did not take effect: %v", err)
	}
	if len(rec.firings) != 2 {
		t.Fatalf("recorded %d firings, want the second and third faults: %+v", len(rec.firings), rec.firings)
	}
	for i, f := range rec.firings {
		if f.Rule != i+2 || f.Attempt != 1 {
			t.Errorf("firing %d says rule %d attempt %d, want rule %d attempt 1", i, f.Rule, f.Attempt, i+2)
		}
	}
}

// TestDrawsDoNotDependOnTheRun is what makes a seed reproduce a run: the run id
// is new every time, so a draw that mixes it in can never be repeated.
func TestDrawsDoNotDependOnTheRun(t *testing.T) {
	sc := parse(t, `
name: flaky
seed: 99
faults:
  - {type: http-error, probability: 0.5}
assert: {}
`)
	decisions := func() string {
		inj := fault.NewInjector(sc, uuid.New(), 0, derive, nil)
		var b strings.Builder
		for attempt := 1; attempt <= 24; attempt++ {
			if inj.Point(context.Background(), fault.AfterTaskStart, "t", attempt) != nil {
				b.WriteByte('x')
			} else {
				b.WriteByte('.')
			}
		}
		return b.String()
	}
	first := decisions()
	for i := 0; i < 5; i++ {
		if again := decisions(); again != first {
			t.Fatalf("two runs with one seed drew differently:\n  %s\n  %s", first, again)
		}
	}
}

// TestDuplicateHappensOnceForTheFaultThatFired: the second delivery used to be
// decided from the target alone, so it happened at points the scenario never
// named and for faults whose draw said no.
func TestDuplicateHappensOnceForTheFaultThatFired(t *testing.T) {
	sc := parse(t, `
name: dup
seed: 1
faults:
  - {type: duplicate-delivery, target: {task: charge, attempt: 1}, at: before-task-ack}
assert: {}
`)
	inj := fault.NewInjector(sc, uuid.New(), 0, derive, nil)
	if inj.ShouldDuplicate("charge", 1) {
		t.Fatal("a duplicate was due before the fault fired")
	}
	if err := inj.Point(context.Background(), fault.BeforeTaskAck, "charge", 1); err != nil {
		t.Fatal(err)
	}
	if !inj.ShouldDuplicate("charge", 1) {
		t.Fatal("the fault fired and no duplicate was due")
	}
	if inj.ShouldDuplicate("charge", 1) {
		t.Fatal("one firing caused two duplicates")
	}
}

// TestEveryRuleGetsItsOwnDuplicate: two rules that asked for a second delivery of
// one attempt used to be recorded as two faults and cause one.
func TestEveryRuleGetsItsOwnDuplicate(t *testing.T) {
	sc := parse(t, `
name: twice
seed: 1
faults:
  - {type: duplicate-delivery, target: {task: charge, attempt: 1}, at: before-task-ack}
  - {type: duplicate-delivery, target: {attempt: 1}, at: before-task-ack}
assert: {}
`)
	inj := fault.NewInjector(sc, uuid.New(), 0, derive, nil)
	if err := inj.Point(context.Background(), fault.BeforeTaskAck, "charge", 1); err != nil {
		t.Fatal(err)
	}
	due := 0
	for ; inj.ShouldDuplicate("charge", 1); due++ {
	}
	if fired := inj.Fired(); fired != 2 || due != fired {
		t.Errorf("%d faults fired and %d second deliveries were due, want 2 of each", fired, due)
	}
}

func TestEffectFaultFiresOnlyOnItsEffect(t *testing.T) {
	sc := parse(t, `
name: effect
seed: 1
faults:
  - {type: http-error, target: {task: pay, effect: capture}, at: after-effect}
assert: {}
`)
	rec := &recorder{}
	inj := fault.NewInjector(sc, uuid.New(), 0, derive, rec.record)
	if err := inj.AfterEffect(context.Background(), "authorise", "pay", 1, nil); err != nil {
		t.Fatalf("fired on another effect: %v", err)
	}
	if err := inj.AfterEffect(context.Background(), "capture", "pay", 1, nil); !fault.IsInjected(err) {
		t.Fatalf("did not fire on its effect: %v", err)
	}
	if len(rec.firings) != 1 || rec.firings[0].Effect != "capture" {
		t.Fatalf("recorded %+v, want one firing on capture", rec.firings)
	}
}

func TestScenarioRejectsFaultsThatCouldNeverFire(t *testing.T) {
	for name, tc := range map[string]struct{ fault, want string }{
		"a point nothing evaluates":    {`{type: latency, at: before-claim}`, "before-claim"},
		"a duplicate before the work":  {`{type: duplicate-delivery, at: after-task-start}`, "duplicate-delivery cannot be injected at after-task-start"},
		"an error after the outcome":   {`{type: http-error, at: after-task-finish}`, "http-error cannot be injected at after-task-finish"},
		"an effect at a point without": {`{type: latency, target: {effect: charge}, at: after-task-start}`, "effect"},
		"a duration that is a number":  {`{type: latency, at: after-task-start, params: {duration: 5}}`, "duration"},
		"a misspelt parameter":         {`{type: latency, at: after-task-start, params: {delay: "5s"}}`, `unknown parameter "delay"`},
		"a parameter crash ignores":    {`{type: worker-crash, at: after-task-start, params: {status: 1}}`, `unknown parameter "status"`},
	} {
		_, err := fault.ParseScenario([]byte("name: x\nseed: 1\nfaults:\n  - " + tc.fault + "\nassert: {}\n"))
		if err == nil {
			t.Errorf("%s: accepted", name)
		} else if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %q does not mention %q", name, err, tc.want)
		}
	}
}

func TestValidateForAWorkflow(t *testing.T) {
	def, err := workflow.Parse([]byte(`
name: pipeline
version: 1
steps:
  - {name: import, handler: h, retry: {max_attempts: 2, initial_delay: "1ms", multiplier: 1, max_delay: "1ms", jitter: 0}}
  - {name: report, handler: h, depends_on: [import]}
`), nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct{ fault, want string }{
		"valid":                 {`{type: latency, target: {task: import, attempt: 2}, at: after-task-start}`, ""},
		"unknown task":          {`{type: latency, target: {task: improt}, at: after-task-start}`, `no task "improt"`},
		"another workflow":      {`{type: latency, target: {workflow: other}, at: after-task-start}`, `"other"`},
		"attempt never reached": {`{type: latency, target: {task: import, attempt: 3}, at: after-task-start}`, "at most 2 attempts"},
		"attempt no task has":   {`{type: latency, target: {attempt: 9}, at: after-task-start}`, "at most 3 attempts"},
		"after the run closed":  {`{type: latency, target: {task: report}, at: after-task-finish}`, "nothing depends on"},
	} {
		sc := parse(t, "name: x\nseed: 1\nfaults:\n  - "+tc.fault+"\nassert: {}\n")
		err := sc.ValidateFor(def)
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: rejected: %v", name, err)
		case tc.want != "" && err == nil:
			t.Errorf("%s: accepted", name)
		case tc.want != "" && !strings.Contains(err.Error(), tc.want):
			t.Errorf("%s: %q does not mention %q", name, err, tc.want)
		}
	}
}

// TestRenderingAScenarioKeepsItsHash: spawned workers read a rendered copy, and
// refuse a scenario whose hash is not the one the run recorded.
func TestRenderingAScenarioKeepsItsHash(t *testing.T) {
	sc := parse(t, `
# a comment, and fields out of order
seed: 7
name: rendered
faults:
  - at: after-effect
    type: latency
    params: {duration: "250ms"}
    target: {effect: charge, task: pay, attempt: 2}
    optional: true
assert: {duplicate_effects: 0, run_status: SUCCEEDED}
expect_failures: [duplicate_effects]
`)
	raw, err := sc.YAML()
	if err != nil {
		t.Fatal(err)
	}
	if again := parse(t, string(raw)); again.Hash != sc.Hash {
		t.Fatalf("rendering changed the hash; the copy was:\n%s", raw)
	}
}
