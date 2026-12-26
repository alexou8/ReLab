package api_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/api"
	"github.com/alexou8/relab/internal/engine"
	"github.com/alexou8/relab/internal/store"
	"github.com/alexou8/relab/internal/testsupport"
	"github.com/alexou8/relab/internal/workflow"
	"github.com/alexou8/relab/sdk"
)

// TestARunsEffectsAreReadAsOfOneMoment commits a charge and its execution while
// they are being read, between the first instrument and the second. Either both
// are shown or neither: a charge without its execution is what the comparison is
// there to find.
func TestARunsEffectsAreReadAsOfOneMoment(t *testing.T) {
	ctx, stop := context.WithTimeout(context.Background(), 20*time.Second)
	defer stop()
	db := testsupport.DB(t)
	eng, err := engine.New(db, engine.Options{})
	if err != nil {
		t.Fatal(err)
	}
	reg := sdk.NewRegistry()
	reg.MustHandle("noop", func(context.Context, *sdk.TaskContext) (any, error) { return nil, nil })
	def, err := workflow.Parse([]byte("name: e\nversion: 1\nsteps:\n  - {name: a, handler: noop}\n"), reg.Set())
	if err != nil {
		t.Fatal(err)
	}
	wf, err := eng.RegisterWorkflow(ctx, def)
	if err != nil {
		t.Fatal(err)
	}
	run, err := eng.CreateRun(ctx, wf, def, engine.CreateRunOptions{Seed: 1})
	if err != nil {
		t.Fatal(err)
	}

	type answer struct {
		effects api.RunEffects
		err     error
	}
	read := make(chan answer, 1)
	err = db.InTx(ctx, func(ctx context.Context, tx store.Conn) error {
		if _, err := tx.Exec(ctx, `LOCK TABLE payment_sink_charges IN ACCESS EXCLUSIVE MODE`); err != nil {
			return err
		}
		go func() {
			effects, err := api.LoadRunEffects(ctx, db, run.ID, 10)
			read <- answer{effects, err}
		}()
		for waiting := false; !waiting; time.Sleep(5 * time.Millisecond) {
			if err := db.Conn().QueryRow(ctx, `
				SELECT EXISTS (SELECT 1 FROM pg_stat_activity
				               WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waiting); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO effect_executions (id, run_id, task_name, effect_key, attempt, worker_id, protected, status, finished_at)
			VALUES ($1, $2, 'a', 'k', 1, $1, true, 'PERFORMED', now())`, uuid.New(), run.ID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO payment_sink_charges (id, run_id, task_name, effect_key, attempt)
			VALUES ($1, $2, 'a', 'k', 1)`, uuid.New(), run.ID)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	got := <-read
	if got.err != nil {
		t.Fatal(got.err)
	}
	if e := got.effects; e.Summary.Executions != len(e.Executions) || len(e.Executions) != len(e.Charges) {
		t.Errorf("%d executions counted, %d listed and %d charges: not one moment",
			e.Summary.Executions, len(e.Executions), len(e.Charges))
	}
}
