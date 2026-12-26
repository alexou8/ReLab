// Package sink is a stand-in for a payment provider.
//
// No money moves and nothing leaves the database. What it reproduces is the
// property that matters to a crash experiment: a system on the other side of
// the worker, which commits a charge the moment it is asked to and neither
// knows nor cares whether the worker lived to hear the answer.
//
// It is instrumented independently of ReLab. It does not read the idempotency
// ledger or the execution log, neither of them reads it, and it does not
// deduplicate unless it is given an idempotency key: doing so for everyone would
// hide exactly the difference this exists to show. Its count is therefore a
// second opinion on the duplicate_effects assertion rather than its input.
package sink

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/store"
)

// Charge is one request the provider accepted.
type Charge struct {
	ID        uuid.UUID
	RunID     uuid.UUID
	TaskName  string
	EffectKey string
	Attempt   int
	ChargedAt time.Time
}

// Provider is the stand-in payment provider.
type Provider struct {
	db *store.DB
}

// New returns a Provider.
func New(db *store.DB) *Provider { return &Provider{db: db} }

// Charge accepts a charge. Once it returns, the charge has happened: it is
// committed in its own statement, outside any transaction the caller has.
func (p *Provider) Charge(ctx context.Context, c Charge) error {
	if _, err := p.db.Conn().Exec(ctx, `
		INSERT INTO payment_sink_charges (id, run_id, task_name, effect_key, attempt)
		VALUES ($1, $2, $3, $4, $5)`,
		uuid.New(), c.RunID, c.TaskName, c.EffectKey, c.Attempt); err != nil {
		return fmt.Errorf("sink: accept charge %q: %w", c.EffectKey, store.Classify(err))
	}
	return nil
}

// ChargeOnce accepts a charge under an idempotency key, the way a provider that
// supports them does: the first request with a key charges, and a repeat is
// answered without charging. repeated reports which of the two happened.
func (p *Provider) ChargeOnce(ctx context.Context, key string, c Charge) (repeated bool, err error) {
	tag, err := p.db.Conn().Exec(ctx, `
		INSERT INTO payment_sink_charges (id, run_id, task_name, effect_key, attempt, idempotency_key)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (idempotency_key) WHERE idempotency_key IS NOT NULL DO NOTHING`,
		uuid.New(), c.RunID, c.TaskName, c.EffectKey, c.Attempt, key)
	if err != nil {
		return false, fmt.Errorf("sink: accept charge %q: %w", c.EffectKey, store.Classify(err))
	}
	return tag.RowsAffected() == 0, nil
}

// ForRun returns the charges a run made, oldest first, up to limit.
func (p *Provider) ForRun(ctx context.Context, runID uuid.UUID, limit int) ([]Charge, error) {
	return ForRun(ctx, p.db.Conn(), runID, limit)
}

// ForRun is Provider.ForRun as part of a transaction.
func ForRun(ctx context.Context, conn store.Conn, runID uuid.UUID, limit int) ([]Charge, error) {
	rows, err := conn.Query(ctx, `
		SELECT id, run_id, task_name, effect_key, attempt, charged_at
		FROM payment_sink_charges
		WHERE run_id = $1
		ORDER BY charged_at, id
		LIMIT $2`, runID, limit)
	if err != nil {
		return nil, fmt.Errorf("sink: list charges of run %s: %w", runID, store.Classify(err))
	}
	defer rows.Close()

	charges := []Charge{}
	for rows.Next() {
		var c Charge
		if err := rows.Scan(&c.ID, &c.RunID, &c.TaskName, &c.EffectKey, &c.Attempt,
			&c.ChargedAt); err != nil {
			return nil, fmt.Errorf("sink: scan a charge of run %s: %w", runID, store.Classify(err))
		}
		charges = append(charges, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sink: list charges of run %s: %w", runID, store.Classify(err))
	}
	return charges, nil
}
