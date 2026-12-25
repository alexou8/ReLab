package engine_test

import (
	"context"
	"errors"
	"slices"
	"testing"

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
