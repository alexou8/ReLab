package engine

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/telemetry"
)

// Coordinator runs the recovery sweep on a timer.
//
// It holds no state. Any number of coordinators may run at once — the sweep
// locks a run before it recovers anything in it, so of two coordinators that
// meet at one the second finds nothing left to do — and a coordinator that restarts resumes
// simply by sweeping again. That is the whole of "coordinator restart
// recovery": there is nothing to resume, because there was nothing in memory.
type Coordinator struct {
	engine   *Engine
	interval time.Duration
	log      *slog.Logger
	// runID, when set, confines the sweep to one run and its own workers.
	runID *uuid.UUID
}

// NewCoordinator returns a coordinator sweeping at the engine's configured
// reaper interval.
func NewCoordinator(e *Engine, log *slog.Logger) *Coordinator {
	if log == nil {
		log = slog.Default()
	}
	return &Coordinator{engine: e, interval: e.timing.ReaperInterval, log: log}
}

// ForRun returns a coordinator that recovers one run and touches nothing else.
func (c *Coordinator) ForRun(runID uuid.UUID) *Coordinator {
	clone := *c
	clone.runID = &runID
	return &clone
}

// Run sweeps until ctx ends.
func (c *Coordinator) Run(ctx context.Context) error {
	c.log.InfoContext(ctx, "coordinator started", "reaper_interval", c.interval)
	ticker := time.NewTicker(c.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			c.log.InfoContext(context.WithoutCancel(ctx), "coordinator stopped")
			return nil
		case <-ticker.C:
			result, err := c.engine.reap(ctx, c.runID)
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				// A failed sweep is retried on the next tick. Exiting would
				// stop recovery entirely, which is strictly worse than a sweep
				// that failed once. What it did get done still counts: one run
				// that cannot be recovered does not keep the others from it.
				c.log.ErrorContext(ctx, "reaper sweep failed", "error", err)
			}
			metrics, _ := telemetry.Meter()
			metrics.RecordLeaseExpiration(ctx, int64(result.LeasesExpired))
			metrics.RecordWorkersLost(ctx, int64(result.WorkersLost))
			if depth, err := c.engine.QueueDepth(ctx); err == nil {
				metrics.RecordQueueDepth(ctx, int64(depth))
			}

			if result.Empty() {
				continue
			}
			c.log.InfoContext(ctx, "reaper sweep",
				"leases_expired", result.LeasesExpired,
				"tasks_requeued", result.TasksRequeued,
				"tasks_dead", result.TasksDead,
				"workers_suspect", result.WorkersSuspect,
				"workers_lost", result.WorkersLost,
				"retries_promoted", result.RetriesPromoted)
		}
	}
}
