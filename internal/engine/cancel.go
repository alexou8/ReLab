package engine

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alexou8/relab/internal/event"
	"github.com/alexou8/relab/internal/store"
)

// ErrRunFinished reports an attempt to cancel a run that has already ended.
var ErrRunFinished = fmt.Errorf("run has already reached a terminal state")

// CancelRun stops a run and every task in it that has not finished.
//
// What cancellation can and cannot do is worth being precise about. Tasks that
// have not started are marked DEAD immediately and will never run. A task that
// is currently executing on a worker is *not* interrupted from here: the
// coordinator has no channel to a worker's goroutine, and inventing one would
// mean the guarantee only holds while that worker is reachable — which is
// exactly when it is least likely to be. Instead the task's lease is expired,
// so the worker discovers the cancellation the same way it discovers any other
// loss of ownership, and the run is closed regardless.
//
// The consequence, stated in docs/reliability.md: a cancelled run may still
// have one in-flight handler running for up to its remaining timeout. Its
// result is discarded.
func (e *Engine) CancelRun(ctx context.Context, runID uuid.UUID, reason string) error {
	err := e.db.InTx(ctx, func(ctx context.Context, tx store.Conn) error {
		// Lock the run first so two concurrent cancellations, or a cancellation
		// racing a task completion, serialise rather than interleaving.
		status, err := lockRun(ctx, tx, runID)
		if err != nil {
			return err
		}
		if status.Terminal() {
			return fmt.Errorf("%w: %s", ErrRunFinished, status)
		}
		if err := status.Transition(RunCancelled); err != nil {
			return err
		}
		// Taken with the run locked, so it says when the run ended and not when
		// the wait for it began.
		now, err := e.timeIn(ctx, tx)
		if err != nil {
			return err
		}

		// Unstarted tasks end here and now.
		if _, err := tx.Exec(ctx, `
			UPDATE tasks
			SET status = 'DEAD', completed_at = $1, updated_at = $1, worker_id = NULL,
			    lease_expires_at = NULL,
			    error = coalesce(error, 'run cancelled')
			WHERE run_id = $2 AND status IN ('PENDING', 'READY', 'RETRYING')`,
			now, runID); err != nil {
			return fmt.Errorf("cancel pending tasks: %w", err)
		}

		// Tasks in flight have their leases expired instead. The worker finds
		// out when it tries to record its outcome and gets ErrLeaseLost.
		if _, err := tx.Exec(ctx, `
			UPDATE tasks SET lease_expires_at = $1, updated_at = $1
			WHERE run_id = $2 AND status IN ('LEASED', 'RUNNING')`,
			now, runID); err != nil {
			return fmt.Errorf("expire leases of cancelled run: %w", err)
		}

		// The event goes first: event.Append refuses to write to a run whose
		// completed_at is set, which is what keeps the terminal event last.
		if _, err := event.Append(ctx, tx, runID, event.RunCancelledPayload{Reason: reason},
			event.Meta{OccurredAt: now}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE runs SET status = 'CANCELLED', completed_at = $1, failure_reason = $2
			WHERE id = $3`, now, nullString(reason), runID); err != nil {
			return fmt.Errorf("cancel run: %w", err)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("engine: cancel run %s: %w", runID, err)
	}
	return nil
}

// cancelledAmong returns those of the runs that have been cancelled.
func (e *Engine) cancelledAmong(ctx context.Context, runs []uuid.UUID) ([]uuid.UUID, error) {
	rows, err := e.db.Conn().Query(ctx,
		`SELECT id FROM runs WHERE id = ANY($1) AND status = 'CANCELLED'`, runs)
	if err != nil {
		return nil, fmt.Errorf("engine: look for cancelled runs: %w", store.Classify(err))
	}
	cancelled, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return nil, fmt.Errorf("engine: look for cancelled runs: %w", store.Classify(err))
	}
	return cancelled, nil
}
