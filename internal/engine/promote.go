package engine

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/event"
	"github.com/alexou8/relab/internal/store"
)

// PromoteDueRetries moves RETRYING tasks whose backoff has elapsed back to
// READY, and returns how many it promoted.
//
// The backoff is enforced by this sweep rather than by a timer in the process
// that saw the failure. A timer would be lost when that process restarts, and
// "the retry never happened because the coordinator was redeployed" is exactly
// the class of bug ReLab exists to make visible.
func (e *Engine) PromoteDueRetries(ctx context.Context, limit int) (int, error) {
	return e.promoteDueRetries(ctx, nil, limit)
}

func (e *Engine) promoteDueRetries(ctx context.Context, runID *uuid.UUID, limit int) (int, error) {
	if limit <= 0 {
		limit = 100
	}
	due, err := e.runsWith(ctx, `status = 'RETRYING' AND scheduled_at <= $1`, runID, limit)
	if err != nil {
		return 0, fmt.Errorf("engine: promote due retries: %w", err)
	}
	promoted := 0
	err = e.recoverRuns(ctx, due, func(ctx context.Context, tx store.Conn, run uuid.UUID) (func(), error) {
		if promoted >= limit {
			return func() {}, nil
		}
		n, err := e.promoteIn(ctx, tx, run, limit-promoted)
		return func() { promoted += n }, err
	})
	if err != nil {
		return promoted, fmt.Errorf("engine: promote due retries: %w", err)
	}
	return promoted, nil
}

func (e *Engine) promoteIn(ctx context.Context, tx store.Conn, runID uuid.UUID, limit int) (int, error) {
	if _, err := lockRun(ctx, tx, runID); err != nil {
		return 0, err
	}
	now, err := e.timeIn(ctx, tx)
	if err != nil {
		return 0, err
	}
	rows, err := tx.Query(ctx, `
		WITH due AS (
			SELECT id FROM tasks
			WHERE run_id = $3 AND status = 'RETRYING' AND scheduled_at <= $1
			ORDER BY scheduled_at
			LIMIT $2
			FOR UPDATE
		)
		UPDATE tasks t
		SET status = 'READY', updated_at = $1
		FROM due
		WHERE t.id = due.id
		RETURNING `+taskColumnsQualified, now, limit, runID)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	tasks, err := collectTasks(rows)
	if err != nil {
		return 0, err
	}
	for _, task := range tasks {
		if _, err := event.Append(ctx, tx, runID, event.TaskScheduledPayload{
			Attempt:     task.Attempt,
			ScheduledAt: now,
		}, event.Meta{TaskName: task.Name, OccurredAt: now}); err != nil {
			return 0, err
		}
	}
	return len(tasks), nil
}

// Progress summarises whether a run can still make progress on its own.
type Progress struct {
	Total    int
	Terminal int
	Runnable int // READY and due
	Waiting  int // RETRYING, or READY but not yet due
	InFlight int // LEASED or RUNNING
	Blocked  int // PENDING, waiting on a dependency
}

// Stalled reports a run that is not finished and yet has nothing that will ever
// move it: no runnable task, nothing in flight, nothing waiting on a timer.
// Only a bug produces this state, so callers should surface it rather than
// wait it out — a stalled run that is polled forever looks exactly like a slow
// one, which is the hardest kind of failure to diagnose.
func (p Progress) Stalled() bool {
	return p.Terminal < p.Total && p.Runnable == 0 && p.InFlight == 0 && p.Waiting == 0
}

// RunProgress counts a run's tasks by what they are waiting for.
func (e *Engine) RunProgress(ctx context.Context, runID uuid.UUID) (Progress, error) {
	now, err := e.Now(ctx)
	if err != nil {
		return Progress{}, err
	}
	var p Progress
	err = e.db.Conn().QueryRow(ctx, `
		SELECT count(*),
		       count(*) FILTER (WHERE status IN ('SUCCEEDED', 'DEAD')),
		       count(*) FILTER (WHERE status = 'READY' AND scheduled_at <= $2),
		       count(*) FILTER (WHERE status = 'RETRYING'
		                           OR (status = 'READY' AND scheduled_at > $2)),
		       count(*) FILTER (WHERE status IN ('LEASED', 'RUNNING')),
		       count(*) FILTER (WHERE status = 'PENDING')
		FROM tasks WHERE run_id = $1`, runID, now).
		Scan(&p.Total, &p.Terminal, &p.Runnable, &p.Waiting, &p.InFlight, &p.Blocked)
	if err != nil {
		return Progress{}, fmt.Errorf("engine: read progress of run %s: %w", runID, store.Classify(err))
	}
	return p, nil
}

// QueueDepth returns how many tasks are runnable or waiting on a retry, which
// is the number that says whether the pool is keeping up.
func (e *Engine) QueueDepth(ctx context.Context) (int, error) {
	var depth int
	if err := e.db.Conn().QueryRow(ctx, `
		SELECT count(*) FROM tasks WHERE status IN ('READY', 'RETRYING')`).Scan(&depth); err != nil {
		return 0, fmt.Errorf("engine: read queue depth: %w", store.Classify(err))
	}
	return depth, nil
}
