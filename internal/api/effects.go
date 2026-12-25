package api

import (
	"context"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/effect"
	"github.com/alexou8/relab/internal/sink"
	"github.com/alexou8/relab/internal/store"
)

// RunEffects is what a run did to the outside world, from two instruments that
// do not read each other: ReLab's execution log, and the payment stand-in's own
// record of the charges that reached it.
//
// `relab export` writes the same structure, so a recording and a live control
// plane give the dashboard one shape.
type RunEffects struct {
	// Summary covers the whole run even when the lists below are truncated.
	Summary    effect.Summary     `json:"summary"`
	Executions []effect.Execution `json:"executions"`
	Charges    []sink.Charge      `json:"charges"`
	// HasMore reports that either list was cut off at the limit.
	HasMore bool `json:"has_more"`
}

// LoadRunEffects reads a run's effects, at most limit of each kind.
func LoadRunEffects(ctx context.Context, db *store.DB, runID uuid.UUID, limit int) (RunEffects, error) {
	log := effect.NewLog(db)
	summary, err := log.Summarize(ctx, runID)
	if err != nil {
		return RunEffects{}, err
	}
	// One past the limit, so a full page and a cut-off one can be told apart.
	executions, err := log.ForRun(ctx, runID, limit+1)
	if err != nil {
		return RunEffects{}, err
	}
	charges, err := sink.New(db).ForRun(ctx, runID, limit+1)
	if err != nil {
		return RunEffects{}, err
	}
	out := RunEffects{Summary: summary, Executions: executions, Charges: charges}
	if len(out.Executions) > limit {
		out.Executions, out.HasMore = out.Executions[:limit], true
	}
	if len(out.Charges) > limit {
		out.Charges, out.HasMore = out.Charges[:limit], true
	}
	return out, nil
}
