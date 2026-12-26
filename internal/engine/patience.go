package engine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/store"
)

// A run may be busy for longer than anyone meant it to be: its transaction is
// slow, or the process that opened it was suspended. That is for the run to
// suffer, not for the rest. So nobody waits for a run without an end, and
// nobody waits with something in hand that others need.

// patience is how long a transaction waits for one lock before it gives up what
// it has, its connection included, and starts again.
const patience = 100 * time.Millisecond

// inTx runs fn in a transaction, and again for as long as it finds a lock taken
// and ctx has not ended. It is for work that has to be done sooner or later, and
// that nobody else is going to do. fn may be called several times and must not
// leave anything behind outside its transaction.
func (e *Engine) inTx(ctx context.Context, fn func(ctx context.Context, tx store.Conn) error) error {
	for {
		err := e.db.InTxWaiting(ctx, patience, fn)
		if !errors.Is(err, store.ErrLockTimeout) {
			return err
		}
		if ctx.Err() != nil {
			return fmt.Errorf("%w: %w", ctx.Err(), err)
		}
	}
}

// eachInTurn calls act for every item. act opens a transaction of its own that
// waits for a lock no longer than it is told to, and answers with
// store.ErrLockTimeout if that was not enough.
//
// The first time round nothing is waited for, so an item that is busy holds up
// none of the others. The busy ones are then come back to until budget has
// passed, and those that still are get returned. Any other error is reported at
// the end, after the items it does not concern.
func eachInTurn[T any](ctx context.Context, items []T, budget time.Duration,
	act func(item T, wait time.Duration) error) (busy []T, err error) {
	var failed []error
	until := time.Now().Add(budget)
	for wait := time.Duration(0); len(items) > 0; wait = patience {
		busy = nil
		for i, item := range items {
			if late := !time.Now().Before(until); ctx.Err() != nil || late && (wait > 0 || len(failed) > 0) {
				return append(busy, items[i:]...), errors.Join(append(failed, ctx.Err())...)
			}
			switch err := act(item, wait); {
			case errors.Is(err, store.ErrLockTimeout):
				busy = append(busy, item)
			case err != nil:
				failed = append(failed, err)
			}
		}
		items = busy
	}
	return nil, errors.Join(failed...)
}

// recoverRuns sees to runs one by one on behalf of a sweep. A sweep may be late
// by a tenth of a lease for the sake of a busy run, which the next one will find
// again; the others have been seen to by then.
func (e *Engine) recoverRuns(ctx context.Context, runs []uuid.UUID,
	recoverRun func(ctx context.Context, tx store.Conn, run uuid.UUID) (done func(), err error)) error {
	_, err := eachInTurn(ctx, runs, e.timing.LeaseDuration/10, func(run uuid.UUID, wait time.Duration) error {
		var done func()
		err := e.db.InTxWaiting(ctx, wait, func(ctx context.Context, tx store.Conn) (err error) {
			done, err = recoverRun(ctx, tx, run)
			return err
		})
		if err != nil {
			return fmt.Errorf("run %s: %w", run, err)
		}
		done()
		return nil
	})
	return err
}
