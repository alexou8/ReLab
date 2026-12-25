package lab

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/engine"
	"github.com/alexou8/relab/internal/fault"
	"github.com/alexou8/relab/internal/faultengine"
	"github.com/alexou8/relab/internal/worker"
	"github.com/alexou8/relab/sdk"
)

// WorkerSpec says which run a worker process is for.
type WorkerSpec struct {
	RunID uuid.UUID
	// ScenarioPath is the scenario the run was created under. It may be empty
	// for a run created under none.
	ScenarioPath string
	Concurrency  int
	Version      string
}

// boundPollInterval is how often a bound worker looks for work. It polls for one
// run that is about to need it, not for whatever a whole deployment may do.
const boundPollInterval = 50 * time.Millisecond

// envLeash tells a worker that its standard input is held open by the lab that
// started it. Without it a killed test, or one that ran into `go test -timeout`,
// would leave workers polling for a run nobody will ever finish.
const envLeash = "RELAB_LAB_LEASH"

// ServeWorker executes one run's tasks until that run ends. It is what a
// worker process started by a lab does.
//
// The scenario is checked against the run before anything is claimed. Finding
// out later would mean finding out through a task that failed for no reason of
// its own.
func ServeWorker(ctx context.Context, eng *engine.Engine, reg *sdk.Registry,
	spec WorkerSpec, log *slog.Logger) error {
	if os.Getenv(envLeash) != "" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		go func() {
			_, _ = io.Copy(io.Discard, os.Stdin)
			cancel()
		}()
	}
	run, err := eng.RunByID(ctx, spec.RunID)
	if err != nil {
		return err
	}
	opts := worker.Options{
		Concurrency: spec.Concurrency, Version: spec.Version, Logger: log,
		PollInterval: boundPollInterval, RunID: &spec.RunID,
	}
	var hash string
	if spec.ScenarioPath != "" {
		scenario, err := fault.LoadScenario(spec.ScenarioPath)
		if err != nil {
			return err
		}
		hash = scenario.Hash
		opts.Faults = faultengine.NewSource(eng, faultengine.StaticLookup(scenario))
	}
	if run.ScenarioHash != hash {
		return fmt.Errorf("lab: run %s was created under scenario %q with hash %q, and this worker "+
			"was given one with hash %q", run.ID, run.ScenarioName, run.ScenarioHash, hash)
	}
	w, err := worker.New(ctx, eng, reg, opts)
	if err != nil {
		return err
	}
	return w.Run(ctx)
}
