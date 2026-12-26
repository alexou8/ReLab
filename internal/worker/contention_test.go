package worker_test

import (
	"context"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/config"
	"github.com/alexou8/relab/internal/engine"
	"github.com/alexou8/relab/internal/event"
	"github.com/alexou8/relab/internal/store"
	"github.com/alexou8/relab/internal/testsupport"
	"github.com/alexou8/relab/internal/worker"
	"github.com/alexou8/relab/internal/workflow"
	"github.com/alexou8/relab/sdk"
)

// TestOneStuckRunDoesNotStopTheRest puts together what the tests of the parts
// look at one by one: workers with fewer connections than tasks, a coordinator
// with as few, tasks that outlast a lease, and one run that somebody keeps locked
// while several tasks of it are in flight. It stays locked until every other run
// is through, so a run that waits for it, however indirectly, never gets there.
func TestOneStuckRunDoesNotStopTheRest(t *testing.T) {
	if testing.Short() {
		t.Skip("it takes several leases; skipped in -short")
	}
	const (
		conns       = 2
		workers     = 3
		concurrency = 4
		others      = 8
	)
	timing := config.Timing{
		LeaseDuration: 3 * time.Second, LeaseRenewInterval: 500 * time.Millisecond,
		HeartbeatInterval: 250 * time.Millisecond, SuspectAfterBeats: 8, LostAfterBeats: 12,
		ReaperInterval: 100 * time.Millisecond, TaskTimeout: 30 * time.Second,
	}
	const stuckYAML = `
name: stuck
version: 1
steps:
  - {name: a, handler: brief, retry: {max_attempts: 9, initial_delay: 10ms, multiplier: 1, max_delay: 10ms, jitter: 0}}
  - {name: b, handler: brief, retry: {max_attempts: 9, initial_delay: 10ms, multiplier: 1, max_delay: 10ms, jitter: 0}}
  - {name: c, handler: brief, retry: {max_attempts: 9, initial_delay: 10ms, multiplier: 1, max_delay: 10ms, jitter: 0}}
  - {name: d, handler: brief, retry: {max_attempts: 9, initial_delay: 10ms, multiplier: 1, max_delay: 10ms, jitter: 0}}
  - {name: e, handler: brief, retry: {max_attempts: 9, initial_delay: 10ms, multiplier: 1, max_delay: 10ms, jitter: 0}}
  - {name: f, handler: brief, retry: {max_attempts: 9, initial_delay: 10ms, multiplier: 1, max_delay: 10ms, jitter: 0}}
`
	// One attempt each: a lease that ran out would fail the run.
	const otherYAML = `
name: other
version: 1
steps:
  - {name: first, handler: brief, retry: {max_attempts: 1}}
  - {name: long, handler: long, depends_on: [first], retry: {max_attempts: 1}}
  - {name: last, handler: brief, depends_on: [long], retry: {max_attempts: 1}}
`
	db := testsupport.DB(t)
	ctx, stop := context.WithTimeout(context.Background(), 90*time.Second)
	defer stop()
	quiet := slog.New(slog.DiscardHandler)
	cfg := store.DefaultConfig(testsupport.DatabaseDSN(t, db))
	cfg.MaxConns = conns
	narrow := func() *engine.Engine {
		t.Helper()
		own, err := store.Open(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		eng, err := engine.New(own, engine.Options{Timing: timing, Logger: quiet})
		if err != nil {
			t.Fatal(err)
		}
		return eng
	}
	eng, err := engine.New(db, engine.Options{Timing: timing, Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}

	entered := make(chan uuid.UUID, 1000)
	work := func(d time.Duration) sdk.Handler {
		return func(ctx context.Context, tc *sdk.TaskContext) (any, error) {
			entered <- tc.RunID
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(d):
			}
			return tc.Do(ctx, "effect", func(context.Context) (any, error) { return "done", nil })
		}
	}
	reg := sdk.NewRegistry()
	reg.MustHandle("brief", work(300*time.Millisecond))
	reg.MustHandle("long", work(timing.LeaseDuration*4/3))
	start := func(yaml string) uuid.UUID {
		t.Helper()
		def, err := workflow.Parse([]byte(yaml), reg.Set())
		if err != nil {
			t.Fatal(err)
		}
		wf, err := eng.RegisterWorkflow(ctx, def)
		if err != nil {
			t.Fatal(err)
		}
		run, err := eng.CreateRun(ctx, wf, def, engine.CreateRunOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return run.ID
	}

	serving, leave := context.WithCancel(ctx)
	defer leave()
	stuck := start(stuckYAML)
	served := make(chan error, workers)
	for range workers {
		own := narrow()
		go func() {
			served <- worker.Serve(serving, own, reg, worker.Options{
				Concurrency: concurrency, PollInterval: 20 * time.Millisecond, Logger: quiet,
			})
		}()
	}
	recovering := narrow()
	go func() { _ = engine.NewCoordinator(recovering, quiet).Run(serving) }()

	// Locked once some of its tasks are being executed, so that there are
	// outcomes to wait with.
	for range 4 {
		if id := <-entered; id != stuck {
			t.Fatalf("run %s started before the only one there was", id)
		}
	}
	release, held := make(chan struct{}), make(chan error, 1)
	freed := make(chan error, 1)
	go func() {
		freed <- db.InTx(ctx, func(ctx context.Context, tx store.Conn) error {
			_, err := tx.Exec(ctx, `SELECT 1 FROM runs WHERE id = $1 FOR NO KEY UPDATE`, stuck)
			held <- err
			<-release
			return err
		})
	}()
	if err := <-held; err != nil {
		t.Fatal(err)
	}
	locked := time.Now()
	rest := make([]uuid.UUID, 0, others)
	for range others {
		rest = append(rest, start(otherYAML))
	}

	journal := func(id uuid.UUID) []event.Type {
		t.Helper()
		events, err := eng.Events(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		types := make([]event.Type, 0, len(events))
		for _, e := range events {
			types = append(types, e.Type)
		}
		return types
	}
	finish := func(id uuid.UUID, limit time.Duration) engine.RunStatus {
		t.Helper()
		for until := time.Now().Add(limit); ; time.Sleep(50 * time.Millisecond) {
			run, err := eng.RunByID(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if run.Status.Terminal() || time.Now().After(until) {
				return run.Status
			}
		}
	}
	limit := locked.Add(30 * time.Second)
	for _, id := range rest {
		if status := finish(id, time.Until(limit)); status != engine.RunSucceeded {
			t.Errorf("run %s is %s, %s after another run was locked: %v", id, status,
				time.Since(locked).Round(time.Millisecond), journal(id))
		}
	}
	if since := time.Since(locked); since < timing.LeaseDuration {
		t.Errorf("the run was locked for %s only, less than a lease", since)
	}
	for _, id := range rest {
		types := journal(id)
		for _, unwanted := range []event.Type{event.TaskLeaseExpired, event.WorkerLost} {
			if slices.Contains(types, unwanted) {
				t.Errorf("run %s has %s, and nothing was wrong with it: %v", id, unwanted, types)
			}
		}
	}
	registered, err := eng.ListWorkers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range registered {
		if w.Status != engine.WorkerHealthy {
			t.Errorf("worker %s is %s, and it was waiting at most", w.ID, w.Status)
		}
	}
	if len(registered) != workers {
		t.Errorf("%d workers registered, want the first %d still", len(registered), workers)
	}

	// The run that was locked has lost time and leases, and nothing else.
	close(release)
	if err := <-freed; err != nil {
		t.Fatal(err)
	}
	if status := finish(stuck, 30*time.Second); status != engine.RunSucceeded {
		t.Errorf("the run that had been locked is %s: %v", status, journal(stuck))
	}
	leave()
	for range workers {
		if err := <-served; err != nil {
			t.Errorf("a worker ended with %v", err)
		}
	}
}
