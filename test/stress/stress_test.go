// Package stress runs crash experiments over and over, with recovery windows so
// short that workers are written off while they are alive, and checks after each
// what no interleaving is allowed to break.
//
// The tests that reproduce one interleaving are next to the code they are about.
// This one is for the interleavings nobody has thought of.
package stress

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"os/exec"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/config"
	"github.com/alexou8/relab/internal/effect"
	"github.com/alexou8/relab/internal/engine"
	"github.com/alexou8/relab/internal/event"
	"github.com/alexou8/relab/internal/fault"
	"github.com/alexou8/relab/internal/idem"
	"github.com/alexou8/relab/internal/lab"
	"github.com/alexou8/relab/internal/replay"
	"github.com/alexou8/relab/internal/store"
	"github.com/alexou8/relab/internal/testsupport"
	"github.com/alexou8/relab/internal/workflow"
	"github.com/alexou8/relab/sdk"
)

const (
	// envFor is how long experiments are started for. The default is enough to
	// notice that something is badly wrong; CI gives it a minute.
	envFor     = "RELAB_STRESS_FOR"
	defaultFor = 8 * time.Second
	// atOnce is how many experiments share the database, and oneLimit how long
	// each may take. An experiment takes a second or two.
	atOnce   = 3
	oneLimit = 45 * time.Second

	envDSN      = "RELAB_STRESS_DSN"
	envRun      = "RELAB_STRESS_RUN"
	envScenario = "RELAB_STRESS_SCENARIO"
)

// Attempts are plentiful, because losing a live worker uses one up and is not
// the workflow's fault.
const definition = `
name: stress
version: 1
steps:
  - {name: split, handler: pay, timeout: 5s, retry: &retry {max_attempts: 25, initial_delay: 5ms, multiplier: 1, max_delay: 5ms, jitter: 0}}
  - {name: left, handler: pay, timeout: 5s, retry: *retry, depends_on: [split]}
  - {name: right, handler: flaky, timeout: 5s, retry: *retry, depends_on: [split]}
  - {name: join, handler: pay, timeout: 5s, retry: *retry, depends_on: [left, right]}
`

func registry() *sdk.Registry {
	reg := sdk.NewRegistry()
	pay := func(ctx context.Context, tc *sdk.TaskContext) (any, error) {
		for _, op := range []string{"authorise", "capture"} {
			if _, err := tc.Do(ctx, op, func(ctx context.Context) (any, error) {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(20 * time.Millisecond):
					return op, nil
				}
			}); err != nil {
				return nil, err
			}
		}
		return "paid", nil
	}
	reg.MustHandle("pay", pay)
	reg.MustHandle("flaky", func(ctx context.Context, tc *sdk.TaskContext) (any, error) {
		if tc.Attempt == 1 {
			return nil, errors.New("not this time")
		}
		return pay(ctx, tc)
	})
	return reg
}

// TestMain makes this binary its own worker, so that under -race the workers are
// checked as well.
func TestMain(m *testing.M) {
	if dsn := os.Getenv(envDSN); dsn != "" {
		if err := serve(dsn); err != nil {
			fmt.Fprintln(os.Stderr, "stress worker:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func serve(dsn string) error {
	ctx := context.Background()
	db, err := store.Open(ctx, store.DefaultConfig(dsn))
	if err != nil {
		return err
	}
	defer db.Close()
	timing, err := config.TimingFromEnv()
	if err != nil {
		return err
	}
	log := slog.New(slog.DiscardHandler)
	eng, err := engine.New(db, engine.Options{Timing: timing, Logger: log})
	if err != nil {
		return err
	}
	return lab.ServeWorker(ctx, eng, registry(), lab.WorkerSpec{
		RunID: uuid.MustParse(os.Getenv(envRun)), ScenarioPath: os.Getenv(envScenario),
		Concurrency: 2, Version: "stress",
	}, log)
}

func TestNoInterleavingBreaksRecovery(t *testing.T) {
	limit := defaultFor
	if raw := os.Getenv(envFor); raw != "" {
		var err error
		if limit, err = time.ParseDuration(raw); err != nil {
			t.Fatalf("%s: %v", envFor, err)
		}
	}
	db := testsupport.DB(t)
	timing := config.DefaultTiming()
	timing.LeaseDuration, timing.LeaseRenewInterval = 400*time.Millisecond, 100*time.Millisecond
	timing.HeartbeatInterval, timing.ReaperInterval = 100*time.Millisecond, 50*time.Millisecond
	eng, err := engine.New(db, engine.Options{Timing: timing, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	def, err := workflow.Parse([]byte(definition), registry().Set())
	if err != nil {
		t.Fatal(err)
	}
	wf, err := eng.RegisterWorkflow(context.Background(), def)
	if err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dsn := testsupport.DatabaseDSN(t, db)
	output := &safeBuffer{}
	bench := &lab.Lab{Engine: eng, WorkerOutput: output, Worker: func(run uuid.UUID, scenario string) *exec.Cmd {
		cmd := exec.Command(self) //nolint:noctx // the lab stops it
		cmd.Env = append(append(os.Environ(), envDSN+"="+dsn, envRun+"="+run.String(), envScenario+"="+scenario),
			timing.Env()...)
		return cmd
	}}

	ctx, stop := context.WithCancel(context.Background())
	var pestering sync.WaitGroup
	pestering.Add(1)
	go func() { defer pestering.Done(); writeOffLiveWorkers(ctx, t, db) }()
	defer func() { stop(); pestering.Wait() }()

	var tally struct {
		sync.Mutex
		runs, faults, lost, duplicates int
	}
	deadline := time.Now().Add(limit)
	var wg sync.WaitGroup
	for lane := range atOnce {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; time.Now().Before(deadline) && !t.Failed(); n++ {
				scenario := randomScenario(t, uint64(lane), uint64(n))
				out, err := bench.Run(ctx, lab.Experiment{
					Workflow: wf, Definition: def, Scenario: scenario, Workers: 2, Timeout: oneLimit,
				})
				if err != nil {
					t.Errorf("lane %d experiment %d: %v", lane, n, err)
					return
				}
				duplicates := check(ctx, t, db, out)
				tally.Lock()
				tally.runs++
				tally.faults += len(out.State.Faults)
				tally.lost += count(out.Events, event.WorkerLost)
				tally.duplicates += duplicates
				tally.Unlock()
			}
		}()
	}
	wg.Wait()
	if bytes.Contains(output.Bytes(), []byte("DATA RACE")) {
		t.Errorf("a worker process has a data race:\n%s", output.Bytes())
	}
	t.Logf("%d runs, %d faults fired, %d workers lost, %d effects repeated within the known window",
		tally.runs, tally.faults, tally.lost, tally.duplicates)
	if tally.runs == 0 || tally.faults == 0 || tally.lost == 0 {
		t.Error("nothing was put under stress")
	}
}

// writeOffLiveWorkers makes workers look silent that are not, which is what a
// suspended machine or a slow network does. The next sweep declares them lost in
// the middle of whatever they are doing.
func writeOffLiveWorkers(ctx context.Context, t *testing.T, db *store.DB) {
	ticker := time.NewTicker(300 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if _, err := db.Conn().Exec(ctx, `
			UPDATE workers SET last_heartbeat = now() - interval '1 hour'
			WHERE id = (SELECT w.id FROM workers w JOIN tasks t ON t.worker_id = w.id
			            WHERE w.status = 'HEALTHY' AND t.status IN ('LEASED', 'RUNNING')
			            ORDER BY random() LIMIT 1)`); err != nil && ctx.Err() == nil {
			t.Errorf("write off a worker: %v", err)
			return
		}
	}
}

// randomScenario picks two faults. The same lane and number pick the same ones.
func randomScenario(t *testing.T, lane, n uint64) *fault.Scenario {
	t.Helper()
	rng := rand.New(rand.NewPCG(lane, n)) //nolint:gosec // reproducible on purpose
	points := []fault.Point{fault.AfterTaskLease, fault.AfterTaskStart, fault.AfterEffect, fault.BeforeTaskAck}
	faults := make([]fault.Fault, 0, 2)
	for range 2 {
		f := fault.Fault{
			Type: fault.WorkerCrash, At: points[rng.IntN(len(points))], Optional: true,
			Target: fault.Target{
				Task: []string{"split", "left", "right", "join"}[rng.IntN(4)], Attempt: 1 + rng.IntN(2),
			},
		}
		switch rng.IntN(4) {
		case 0:
			f.Type, f.Params = fault.Latency, map[string]any{"duration": "150ms"}
		case 1:
			f.Type, f.At = fault.DuplicateDelivery, fault.BeforeTaskAck
		}
		faults = append(faults, f)
	}
	scenario, err := fault.Build(fault.Scenario{Name: "stress", Seed: 1, Faults: faults})
	if err != nil {
		t.Fatal(err)
	}
	return scenario
}

// check holds one finished run against the guarantees, and returns how many
// effects were repeated in the window no ledger covers.
func check(ctx context.Context, t *testing.T, db *store.DB, out *lab.Outcome) (duplicates int) {
	t.Helper()
	broken := func(format string, args ...any) {
		t.Helper()
		t.Errorf("run %s: "+format, append([]any{out.RunID}, args...)...)
	}
	if out.TimedOut || out.State.Status != replay.StatusSucceeded {
		broken("ended %s, timed out=%v, unfinished %v", out.State.Status, out.TimedOut, out.Unfinished)
	}
	if !out.Audit.Match() {
		broken("the journal and the tables disagree: %v", out.Audit.Divergences)
	}

	// Nothing is recorded for an attempt after it was taken away, nor by a
	// worker after it was written off.
	type attempt struct {
		task string
		n    int
	}
	over := map[attempt]event.Type{}
	gone := map[uuid.UUID]bool{}
	expired := map[string]int{}
	for i, e := range out.Events {
		if terminal := e.Type == event.RunSucceeded; terminal != (i == len(out.Events)-1) {
			broken("event %d of %d is %s", i+1, len(out.Events), e.Type)
		}
		var body struct {
			Attempt int `json:"attempt"`
		}
		if err := json.Unmarshal(e.Payload, &body); err != nil {
			broken("event %d: %v", e.Seq, err)
		}
		key := attempt{e.TaskName, body.Attempt}
		switch e.Type {
		case event.WorkerLost:
			gone[*e.WorkerID] = true
		case event.TaskLeased, event.TaskStarted, event.TaskSucceeded, event.TaskFailed:
			if e.WorkerID != nil && gone[*e.WorkerID] {
				broken("%s of %s attempt %d by a worker already lost", e.Type, e.TaskName, body.Attempt)
			}
			if end, ok := over[key]; ok {
				broken("%s of %s attempt %d after its %s", e.Type, e.TaskName, body.Attempt, end)
			}
			if e.Type == event.TaskSucceeded || e.Type == event.TaskFailed {
				over[key] = e.Type
			}
		case event.TaskLeaseExpired:
			if end, ok := over[key]; ok {
				broken("the lease of %s attempt %d expired after its %s", e.TaskName, body.Attempt, end)
			}
			over[key] = e.Type
			expired[e.TaskName]++
		}
	}

	// An effect may be repeated only by an attempt that followed one whose lease
	// was lost before the effect was on record, and is on record once.
	times := map[string]int{}
	for _, e := range out.Effects {
		if e.Status != effect.Failed && e.Status != effect.Deduplicated {
			if times[e.EffectKey]++; times[e.EffectKey] > 1 {
				duplicates++
			}
			if n := times[e.EffectKey]; n > 1+expired[e.TaskName] {
				broken("%s was performed %d times and %s lost its lease %d times", e.EffectKey, n, e.TaskName, expired[e.TaskName])
			}
		}
	}
	recorded, err := idem.New(db).CountForRun(ctx, out.RunID)
	if err != nil || recorded != 8 {
		broken("%d effects on record (%v), want 8", recorded, err)
	}
	return duplicates
}

func count(events []event.Event, kind event.Type) int {
	n := 0
	for _, e := range events {
		if e.Type == kind {
			n++
		}
	}
	return n
}

// safeBuffer collects what several processes print.
type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.buf.Bytes())
}
