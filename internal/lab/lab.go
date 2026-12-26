package lab

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/assert"
	"github.com/alexou8/relab/internal/config"
	"github.com/alexou8/relab/internal/effect"
	"github.com/alexou8/relab/internal/engine"
	"github.com/alexou8/relab/internal/event"
	"github.com/alexou8/relab/internal/fault"
	"github.com/alexou8/relab/internal/faultengine"
	"github.com/alexou8/relab/internal/replay"
	"github.com/alexou8/relab/internal/workflow"
	"github.com/alexou8/relab/sdk"
)

// Lab runs experiments. It is safe for concurrent use.
type Lab struct {
	Engine *engine.Engine
	// Registry holds the handlers, for experiments driven in this process.
	Registry *sdk.Registry
	// Worker builds the command that starts one worker process.
	Worker WorkerCommand
	// WorkerOutput receives what the worker processes print. Nil discards it;
	// the end of it is still quoted when workers cannot stay up.
	WorkerOutput io.Writer
	Logger       *slog.Logger
}

// Experiment is one run to perform.
type Experiment struct {
	Workflow   engine.Workflow
	Definition *workflow.Definition
	Scenario   *fault.Scenario
	// Seed replaces the scenario's when it is not zero.
	Seed int64
	// Workers is how many worker processes execute the run. Zero drives it in
	// this process, which a scenario that kills its worker does not allow.
	Workers int
	Timeout time.Duration
	// CorrelationID is recorded on the run, to find it by later.
	CorrelationID string
}

// Outcome is what an experiment produced.
type Outcome struct {
	RunID  uuid.UUID
	Report *assert.Report
	Audit  *replay.Report
	State  *replay.RunState
	// Events is the journal State was replayed from.
	Events []event.Event
	// Effects is every measured effect execution, oldest first.
	Effects []effect.Execution
	// TimedOut reports that the run had not finished in time. Everything else
	// describes it as it stood once its workers had stopped, which may be
	// finished: too late is not in time. A run still open is then cancelled.
	TimedOut bool
	// Unfinished is the tasks that had not succeeded when the time was up,
	// sorted. It is not what State says, which includes what the workers still
	// got done while they were leaving.
	Unfinished []string
}

// cleanupTimeout bounds what is written after the caller has given up.
const cleanupTimeout = 10 * time.Second

// Timing returns the recovery windows experiments use unless the environment
// says otherwise. Production's thirty-second lease would make every crash cost
// half a minute; the relationships between the values are what matter, and they
// are kept.
func Timing() (config.Timing, error) {
	timing := config.DefaultTiming()
	timing.LeaseDuration = 2 * time.Second
	timing.LeaseRenewInterval = 500 * time.Millisecond
	timing.HeartbeatInterval = 300 * time.Millisecond
	timing.ReaperInterval = 100 * time.Millisecond
	return config.TimingFromEnvOver(timing)
}

// Run performs one experiment.
//
// The error is for an experiment that could not be carried out. A run that
// failed, or never finished, is an outcome.
func (l *Lab) Run(ctx context.Context, e Experiment) (*Outcome, error) {
	if e.Workers <= 0 && e.Scenario.NeedsSeparateWorkers() {
		return nil, fmt.Errorf("lab: scenario %q kills the worker process, which here would be this one",
			e.Scenario.Name)
	}
	if err := e.Scenario.ValidateFor(e.Definition); err != nil {
		return nil, err
	}
	seed := e.Scenario.Seed
	if e.Seed != 0 {
		seed = e.Seed
	}
	run, err := l.Engine.CreateRun(ctx, e.Workflow, e.Definition, engine.CreateRunOptions{
		ScenarioName: e.Scenario.Name, ScenarioHash: e.Scenario.Hash,
		Exclusive: true, Seed: seed, CorrelationID: e.CorrelationID,
	})
	if err != nil {
		return nil, err
	}
	// Whatever happens from here on, nothing is left running or claimable. The
	// run is exclusive, so nobody else would ever finish it.
	defer func() {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer stop()
		l.abandon(cleanup, run.ID)
	}()

	execute := l.runInProcess
	if e.Workers > 0 {
		execute = l.runWithWorkers
	}
	// The journal is dated by the database, whose clock need not agree with this
	// machine's, so what is compared with the journal is as well.
	started, err := l.Engine.Now(ctx)
	if err != nil {
		return nil, err
	}
	deadline := started.Add(e.Timeout)
	runCtx, cancel := context.WithTimeout(ctx, e.Timeout)
	err = execute(runCtx, run.ID, e)
	timedOut := errors.Is(runCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
	cancel()

	switch {
	case ctx.Err() != nil:
		return nil, fmt.Errorf("lab: run %s interrupted: %w", run.ID, ctx.Err())
	case err != nil && !timedOut:
		return nil, err
	}
	// The journal is read as it stood, before the run is closed, and on a time of
	// its own: ctx may end now without making the outcome any less true.
	reading, stop := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer stop()
	outcome, err := l.Evaluate(reading, e.Scenario, run.ID)
	if err != nil {
		return nil, err
	}
	final, err := l.Engine.RunByID(reading, run.ID)
	if err != nil {
		return nil, err
	}
	// Decided by when the run ended, not by whether it has by now. Workers are
	// given a moment to leave after the time is up, and may finish it in that.
	if final.CompletedAt == nil || final.CompletedAt.After(deadline) {
		outcome.TimedOut = true
		outcome.Unfinished = unfinishedAt(outcome.Events, e.Definition, deadline)
		outcome.Report.FailLate(e.Timeout)
	}
	return outcome, nil
}

// unfinishedAt returns the tasks a journal does not have succeeding by a given
// time.
func unfinishedAt(events []event.Event, def *workflow.Definition, at time.Time) []string {
	done := map[string]bool{}
	for _, e := range events {
		if e.Type == event.TaskSucceeded && !e.OccurredAt.After(at) {
			done[e.TaskName] = true
		}
	}
	var names []string
	for _, step := range def.Steps {
		if !done[step.Name] {
			names = append(names, step.Name)
		}
	}
	slices.Sort(names)
	return names
}

// abandon closes a run that did not finish and marks its workers gone.
func (l *Lab) abandon(ctx context.Context, runID uuid.UUID) {
	if err := l.Engine.CancelRun(ctx, runID, "the experiment ended before the run did"); err != nil &&
		!errors.Is(err, engine.ErrRunFinished) {
		l.log().WarnContext(ctx, "could not close an unfinished run", "run_id", runID, "error", err)
	}
	if err := l.Engine.CloseRunWorkers(ctx, runID); err != nil {
		l.log().WarnContext(ctx, "could not close the run's workers", "run_id", runID, "error", err)
	}
}

func (l *Lab) runInProcess(ctx context.Context, runID uuid.UUID, e Experiment) error {
	source := faultengine.NewSource(l.Engine, faultengine.StaticLookup(e.Scenario))
	return l.Engine.DriveWithFaults(ctx, runID, l.Registry, source)
}

func (l *Lab) runWithWorkers(ctx context.Context, runID uuid.UUID, e Experiment) error {
	path, remove, err := writeScenario(e.Scenario)
	if err != nil {
		return err
	}
	// Workers are always cleaned up, including on a failure to start partway
	// through, and before the file they were started with is removed.
	defer remove()
	pool := newPool(l, runID, path, restartLimit(e.Definition))
	defer pool.stop()
	if err := pool.start(e.Workers); err != nil {
		return err
	}

	// The coordinator runs here. A worker killed by the scenario releases
	// nothing, so without a sweep the run would simply hang, and the scenario
	// would be testing the caller's patience rather than ReLab's recovery.
	coordinatorCtx, stopCoordinator := context.WithCancel(ctx)
	coordinatorDone := make(chan struct{})
	defer func() { stopCoordinator(); <-coordinatorDone }()
	go func() {
		defer close(coordinatorDone)
		_ = engine.NewCoordinator(l.Engine, l.log()).ForRun(runID).Run(coordinatorCtx)
	}()

	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		run, err := l.Engine.RunByID(ctx, runID)
		if err != nil {
			return err
		}
		if run.Status.Terminal() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-pool.failed:
			return err
		case <-ticker.C:
		}
	}
}

// restartLimit is how many times workers may be replaced before it is concluded
// that they cannot run at all. Every attempt of every task may end in a crash
// and the run still be making progress; anything past that is a worker that
// fails on start.
func restartLimit(def *workflow.Definition) int {
	limit := 5
	for _, step := range def.Steps {
		limit += def.RetryFor(step.Name).MaxAttempts
	}
	return limit
}

// writeScenario puts the scenario where a worker process can read it. The
// rendered form keeps the hash, so the worker can check what it was given.
func writeScenario(s *fault.Scenario) (path string, remove func(), err error) {
	raw, err := s.YAML()
	if err != nil {
		return "", nil, err
	}
	dir, err := os.MkdirTemp("", "relab-lab-")
	if err != nil {
		return "", nil, fmt.Errorf("lab: make a directory for the scenario: %w", err)
	}
	remove = func() { _ = os.RemoveAll(dir) }
	path = filepath.Join(dir, "scenario.yaml")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		remove()
		return "", nil, fmt.Errorf("lab: write the scenario: %w", err)
	}
	return path, remove, nil
}

// Evaluate replays a run, audits it, and checks the scenario's assertions.
func (l *Lab) Evaluate(ctx context.Context, scenario *fault.Scenario, runID uuid.UUID) (*Outcome, error) {
	events, err := l.Engine.Events(ctx, runID)
	if err != nil {
		return nil, err
	}
	state, audit, err := replay.AuditRun(ctx, l.Engine.DB(), runID)
	if err != nil {
		return nil, err
	}
	// Measured, not derived: one row per execution, written around the effect
	// itself. Working it out from attempts and suppressions cannot tell an
	// attempt that failed before its effect from one that repeated it.
	executions := effect.NewLog(l.Engine.DB())
	summary, err := executions.Summarize(ctx, runID)
	if err != nil {
		return nil, err
	}
	// All of them: whoever looks for a repeat in a list that was cut short finds
	// none after the cut, and has no way of knowing.
	effects, err := executions.ForRun(ctx, runID, 0)
	if err != nil {
		return nil, err
	}
	return &Outcome{
		RunID: runID, State: state, Events: events, Audit: audit, Effects: effects,
		Report: assert.EvaluateAudited(scenario, state, events, summary, audit),
	}, nil
}

func (l *Lab) log() *slog.Logger {
	if l.Logger == nil {
		return slog.New(slog.DiscardHandler)
	}
	return l.Logger
}
