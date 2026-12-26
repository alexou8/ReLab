package engine_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/engine"
	"github.com/alexou8/relab/internal/event"
	"github.com/alexou8/relab/sdk"
)

const jitteryYAML = `
name: jittery
version: 1
steps:
  - {name: only, handler: fail, retry: {max_attempts: 4, initial_delay: "80ms", multiplier: 1, max_delay: "80ms", jitter: 0.9}}
`

// TestTheSameSeedGivesTheSameRetryDelays: the delay used to be drawn from the
// seed and the run's own id, so giving the seed back did not give the delay
// back.
func TestTheSameSeedGivesTheSameRetryDelays(t *testing.T) {
	f := newFixture(t, jitteryYAML, map[string]sdk.Handler{
		"fail": func(context.Context, *sdk.TaskContext) (any, error) { return nil, errors.New("no") },
	})
	delays := func(seed int64) []int64 {
		run := f.drive(f.start(engine.CreateRunOptions{Seed: seed}))
		events, err := f.eng.Events(f.ctx, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		var out []int64
		for _, e := range events {
			if e.Type != event.TaskRetryScheduled {
				continue
			}
			var p event.TaskRetryScheduledPayload
			if err := event.Decode(e.Payload, &p); err != nil {
				t.Fatal(err)
			}
			out = append(out, p.DelayMS)
		}
		return out
	}
	first, second, other := delays(4242), delays(4242), delays(9999)
	if len(first) != 3 || !slices.Equal(first, second) {
		t.Errorf("two runs with one seed backed off differently: %v and %v", first, second)
	}
	if slices.Equal(first, other) {
		t.Errorf("two seeds backed off identically (%v); the seed is not reaching the jitter", first)
	}
}

func (f *fixture) registerFor(runID *uuid.UUID) uuid.UUID {
	f.t.Helper()
	id, err := f.eng.RegisterWorker(f.ctx, engine.WorkerRegistration{Hostname: "w", Capacity: 1, RunID: runID})
	if err != nil {
		f.t.Fatalf("register worker: %v", err)
	}
	return id
}

// claims returns the runs whose tasks one claim took.
func (f *fixture) claims(claimed []engine.ClaimedTask, err error) []uuid.UUID {
	f.t.Helper()
	if err != nil {
		f.t.Fatalf("claim: %v", err)
	}
	out := make([]uuid.UUID, 0, len(claimed))
	for _, c := range claimed {
		out = append(out, c.RunID)
	}
	return out
}

// TestAnOrdinaryWorkerCannotTakeAnExperimentsWork: it would execute the task
// with no faults, and the run would record a recovery nobody needed.
func TestAnOrdinaryWorkerCannotTakeAnExperimentsWork(t *testing.T) {
	f := newFixture(t, linearYAML, map[string]sdk.Handler{"ok": okHandler})
	experiment := f.start(engine.CreateRunOptions{ScenarioName: "s", ScenarioHash: "h1", Exclusive: true}).ID
	scenario := f.start(engine.CreateRunOptions{ScenarioName: "s", ScenarioHash: "h1"}).ID

	plain := f.registerFor(nil)
	if got := f.claims(f.eng.ClaimTasks(f.ctx, plain, 10)); len(got) != 0 {
		t.Fatalf("a worker with no scenario claimed from %v", got)
	}
	if got := f.claims(f.eng.ClaimTasksWithScenario(f.ctx, plain, "s", "h2", 10)); len(got) != 0 {
		t.Fatalf("a worker holding another version of the scenario claimed from %v", got)
	}
	if got := f.claims(f.eng.ClaimTasksForRun(f.ctx, plain, experiment, 10)); len(got) != 0 {
		t.Fatal("asking for an exclusive run by name was enough to get it")
	}
	if got := f.claims(f.eng.ClaimTasksWithScenario(f.ctx, plain, "s", "h1", 10)); !slices.Equal(got, []uuid.UUID{scenario}) {
		t.Fatalf("a worker holding the scenario claimed from %v, want the shared run only", got)
	}
	if got := f.claims(f.eng.ClaimTasks(f.ctx, f.registerFor(&experiment), 10)); !slices.Equal(got, []uuid.UUID{experiment}) {
		t.Fatalf("the experiment's own worker claimed from %v", got)
	}
}

// TestABoundWorkerTakesNothingElse: it is about to be killed on purpose, and
// must not be holding somebody else's task when it is.
func TestABoundWorkerTakesNothingElse(t *testing.T) {
	f := newFixture(t, linearYAML, map[string]sdk.Handler{"ok": okHandler})
	other := f.start(engine.CreateRunOptions{}).ID
	mine := f.start(engine.CreateRunOptions{Exclusive: true}).ID
	bound := f.registerFor(&mine)

	if got := f.claims(f.eng.ClaimTasks(f.ctx, bound, 10)); !slices.Equal(got, []uuid.UUID{mine}) {
		t.Fatalf("claimed from %v, want only %s", got, mine)
	}
	if got := f.claims(f.eng.ClaimTasksForRun(f.ctx, bound, other, 10)); len(got) != 0 {
		t.Fatal("a bound worker was given another run's task")
	}
}

// TestReapingOneRunLeavesTheRestAlone: an experiment's idea of a silent worker
// is a second or two, and applied to the whole database it declared healthy
// workers lost and handed their tasks on.
func TestReapingOneRunLeavesTheRestAlone(t *testing.T) {
	f := newTimedFixture(t, linearYAML, map[string]sdk.Handler{"ok": okHandler}, fastTiming())
	ordinary := f.start(engine.CreateRunOptions{}).ID
	experiment := f.start(engine.CreateRunOptions{Exclusive: true}).ID
	bystander, victim := f.registerFor(nil), f.registerFor(&experiment)
	f.claims(f.eng.ClaimTasks(f.ctx, bystander, 1))
	f.claims(f.eng.ClaimTasks(f.ctx, victim, 1))

	waitFor(t, 10*time.Second, func() bool {
		if _, err := f.eng.ReapRun(f.ctx, experiment); err != nil {
			t.Fatal(err)
		}
		return workerStatus(t, f, victim) == engine.WorkerLost
	})
	if got := workerStatus(t, f, bystander); got != engine.WorkerHealthy {
		t.Errorf("sweeping one run left an unrelated worker %s", got)
	}
	if slices.Contains(f.types(ordinary), event.TaskLeaseExpired) {
		t.Error("sweeping one run expired another run's lease")
	}
	if !slices.Contains(f.types(experiment), event.TaskRequeued) {
		t.Error("the swept run's task was not recovered")
	}
}
