// Package effect measures how many times each external effect was executed.
//
// It is an instrument, not a mechanism. The idempotency ledger (package idem)
// decides whether an effect runs; this package writes down that it did, once
// per execution, under the effect's identity. Keeping the two apart is what
// lets one check the other: the ledger's primary key makes a second row
// impossible, so the ledger can never be the thing that reveals a duplicate.
//
// What it cannot see, precisely:
//
//   - An effect performed outside sdk.TaskContext.Do and DoUnprotected. ReLab is
//     never told about it.
//   - An effect that happened and reported failure. It is recorded FAILED and
//     counted as not having happened, which is the ledger's reading too.
//   - Whether an execution with no recorded outcome happened. The process died
//     inside the effect or before it could say; it is counted as having
//     happened, because missing a duplicate is worse than reporting a possible
//     one, and Summary.Unresolved says how many counts rest on that.
package effect

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/store"
	"github.com/alexou8/relab/sdk"
)

// Status is what is known about one execution.
type Status string

// The states an execution is recorded in.
const (
	// Started means the effect was entered and nothing has been heard since.
	Started Status = "STARTED"
	// Performed means the effect returned without an error.
	Performed Status = "PERFORMED"
	// Failed means the effect returned an error.
	Failed Status = "FAILED"
	// Deduplicated means the body ran and the downstream answered that it had
	// already accepted this effect, so it did not happen again. It rests on the
	// handler's word, given with sdk.Deduplicated.
	Deduplicated Status = "DEDUPLICATED"
)

// Execution is one time an effect's body was entered.
type Execution struct {
	ID       uuid.UUID
	RunID    uuid.UUID
	TaskName string
	// EffectKey is the effect's identity: two executions with the same key are
	// the same logical effect performed twice.
	EffectKey string
	Attempt   int
	WorkerID  uuid.UUID
	// Protected reports whether the execution went through the ledger.
	Protected  bool
	Status     Status
	StartedAt  time.Time
	FinishedAt *time.Time
}

// Op returns the operation name an effect key was built from: the part after
// the run and the task, which is what the handler called the effect.
func Op(runID uuid.UUID, taskName, key string) string {
	return strings.TrimPrefix(key, sdk.IdempotencyKey(runID, taskName, ""))
}

// Summary is what a run's executions add up to.
type Summary struct {
	// Executions counts those that happened or may have: everything but FAILED
	// and DEDUPLICATED.
	Executions int
	// Unresolved is how many of them have no recorded outcome.
	Unresolved int
	// Duplicates counts executions beyond the first for each effect.
	Duplicates int
}

// Log records executions in PostgreSQL.
type Log struct {
	db *store.DB
}

// NewLog returns a Log.
func NewLog(db *store.DB) *Log { return &Log{db: db} }

// Begin records that an effect is about to be executed and returns the
// execution's id. It commits on its own, before the effect runs, so that a
// process killed inside the effect leaves a row behind.
func (l *Log) Begin(ctx context.Context, e Execution) (uuid.UUID, error) {
	return Begin(ctx, l.db.Conn(), e)
}

// Begin is Log.Begin as part of a transaction, for a caller that has a condition
// to check with it. It counts for nothing until that commits.
func Begin(ctx context.Context, conn store.Conn, e Execution) (uuid.UUID, error) {
	id := uuid.New()
	if _, err := conn.Exec(ctx, `
		INSERT INTO effect_executions
			(id, run_id, task_name, effect_key, attempt, worker_id, protected, status)
		VALUES ($1, $2, $3, $4, $5, $6, $7, 'STARTED')`,
		id, e.RunID, e.TaskName, e.EffectKey, e.Attempt, e.WorkerID, e.Protected); err != nil {
		return uuid.Nil, fmt.Errorf("effect: record the start of %q: %w", e.EffectKey, store.Classify(err))
	}
	return id, nil
}

// Finish records an execution's outcome.
func (l *Log) Finish(ctx context.Context, id uuid.UUID, status Status) error {
	if _, err := l.db.Conn().Exec(ctx, `
		UPDATE effect_executions SET status = $2, finished_at = now()
		WHERE id = $1 AND status = 'STARTED'`, id, string(status)); err != nil {
		return fmt.Errorf("effect: record the outcome of execution %s: %w", id, store.Classify(err))
	}
	return nil
}

// Summarize counts a run's executions and duplicates.
func (l *Log) Summarize(ctx context.Context, runID uuid.UUID) (Summary, error) {
	return Summarize(ctx, l.db.Conn(), runID)
}

// Summarize is Log.Summarize as part of a transaction.
func Summarize(ctx context.Context, conn store.Conn, runID uuid.UUID) (Summary, error) {
	var s Summary
	err := conn.QueryRow(ctx, `
		SELECT coalesce(sum(n), 0), coalesce(sum(unresolved), 0), coalesce(sum(n - 1), 0)
		FROM (
			SELECT count(*) AS n, count(*) FILTER (WHERE status = 'STARTED') AS unresolved
			FROM effect_executions
			WHERE run_id = $1 AND status NOT IN ('FAILED', 'DEDUPLICATED')
			GROUP BY effect_key
		) per_effect`, runID).Scan(&s.Executions, &s.Unresolved, &s.Duplicates)
	if err != nil {
		return Summary{}, fmt.Errorf("effect: summarize run %s: %w", runID, store.Classify(err))
	}
	return s, nil
}

// ForRun returns a run's executions, oldest first: at most limit of them, or
// every one if limit is 0.
func (l *Log) ForRun(ctx context.Context, runID uuid.UUID, limit int) ([]Execution, error) {
	return ForRun(ctx, l.db.Conn(), runID, limit)
}

// ForRun is Log.ForRun as part of a transaction.
func ForRun(ctx context.Context, conn store.Conn, runID uuid.UUID, limit int) ([]Execution, error) {
	rows, err := conn.Query(ctx, `
		SELECT id, run_id, task_name, effect_key, attempt, worker_id, protected, status,
		       started_at, finished_at
		FROM effect_executions
		WHERE run_id = $1
		ORDER BY started_at, id
		LIMIT nullif($2, 0)`, runID, limit)
	if err != nil {
		return nil, fmt.Errorf("effect: list executions of run %s: %w", runID, store.Classify(err))
	}
	defer rows.Close()

	executions := []Execution{}
	for rows.Next() {
		var e Execution
		if err := rows.Scan(&e.ID, &e.RunID, &e.TaskName, &e.EffectKey, &e.Attempt, &e.WorkerID,
			&e.Protected, &e.Status, &e.StartedAt, &e.FinishedAt); err != nil {
			return nil, fmt.Errorf("effect: scan an execution of run %s: %w", runID, store.Classify(err))
		}
		executions = append(executions, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("effect: list executions of run %s: %w", runID, store.Classify(err))
	}
	return executions, nil
}
