package faultengine_test

import (
	"context"
	"testing"

	"github.com/alexou8/relab/internal/engine"
	"github.com/alexou8/relab/internal/fault"
	"github.com/alexou8/relab/internal/faultengine"
	"github.com/alexou8/relab/internal/testsupport"
	"github.com/alexou8/relab/internal/workflow"
)

// TestAnEditedScenarioIsNotSubstituted: the name used to be enough, so editing
// the file between creating a run and executing it ran different faults under
// the recorded hash of the old ones.
func TestAnEditedScenarioIsNotSubstituted(t *testing.T) {
	ctx := context.Background()
	eng, err := engine.New(testsupport.DB(t), engine.Options{})
	if err != nil {
		t.Fatal(err)
	}
	def, err := workflow.Parse([]byte("name: w\nversion: 1\nsteps:\n  - {name: a, handler: h}\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	wf, err := eng.RegisterWorkflow(ctx, def)
	if err != nil {
		t.Fatal(err)
	}
	load := func(seed string) *fault.Scenario {
		sc, err := fault.ParseScenario([]byte("name: s\nseed: " + seed + "\nassert: {}\n"))
		if err != nil {
			t.Fatal(err)
		}
		return sc
	}
	original, edited := load("1"), load("2")
	run, err := eng.CreateRun(ctx, wf, def, engine.CreateRunOptions{
		ScenarioName: original.Name, ScenarioHash: original.Hash, Seed: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if points, err := faultengine.NewSource(eng, faultengine.StaticLookup(original)).For(ctx, run.ID); err != nil || points == nil {
		t.Fatalf("the recorded scenario was refused: %v", err)
	}
	if _, err := faultengine.NewSource(eng, faultengine.StaticLookup(edited)).For(ctx, run.ID); err == nil {
		t.Fatal("a scenario with the same name and other contents was accepted")
	}
}
