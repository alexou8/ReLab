package process

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/config"
	"github.com/alexou8/relab/internal/engine"
	"github.com/alexou8/relab/internal/fault"
	"github.com/alexou8/relab/internal/lab"
	"github.com/alexou8/relab/internal/testsupport"
	"github.com/alexou8/relab/internal/workflow"
	"github.com/alexou8/relab/sdk"
)

// bench is a lab whose workers are real relab processes.
type bench struct {
	*lab.Lab
	dsn    string
	binary string
	wf     engine.Workflow
	def    *workflow.Definition
}

func newBench(t *testing.T, definition string) *bench {
	t.Helper()
	db := testsupport.DB(t)
	timing, err := lab.Timing()
	if err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(db, engine.Options{Timing: timing})
	if err != nil {
		t.Fatal(err)
	}
	reg := sdk.NewRegistry()
	registerExamples(t, reg)
	def, err := workflow.Parse([]byte(definition), reg.Set())
	if err != nil {
		t.Fatal(err)
	}
	wf, err := eng.RegisterWorkflow(context.Background(), def)
	if err != nil {
		t.Fatal(err)
	}
	b := &bench{
		dsn: testsupport.DatabaseDSN(t, db), binary: testsupport.BuildRelab(t), wf: wf, def: def,
	}
	b.Lab = &lab.Lab{Engine: eng, Registry: reg, Worker: func(run uuid.UUID, scenario string) *exec.Cmd {
		return b.command("worker", "--concurrency", "1", "--run", run.String(), "--scenario", scenario)
	}}
	return b
}

func (b *bench) command(args ...string) *exec.Cmd {
	cmd := exec.Command(b.binary, args...) //nolint:noctx // stopped by its owner
	cmd.Env = append(append(os.Environ(), config.EnvDSN+"="+b.dsn, "RELAB_LOG_LEVEL=warn"),
		b.Engine.Timing().Env()...)
	return cmd
}

func crash(t *testing.T, task string) *fault.Scenario {
	t.Helper()
	zero := 0
	sc, err := fault.Build(fault.Scenario{
		Name: "crash-" + task, Seed: 1,
		Faults: []fault.Fault{{
			Type: fault.WorkerCrash, At: fault.AfterTaskStart,
			Target: fault.Target{Task: task, Attempt: 1},
		}},
		Assert: fault.Assertions{RunStatus: "SUCCEEDED", LostTasks: &zero},
	})
	if err != nil {
		t.Fatal(err)
	}
	return sc
}

const twoSteps = `
name: two-steps
version: 1
steps:
  - {name: import, handler: import_csv}
  - {name: summary, handler: summarize, depends_on: [import]}
`

// TestExperimentsShareADatabaseWithoutTouchingEachOther runs two crash
// experiments at once, in a database an ordinary worker and an ordinary run are
// also using. Before runs were isolated the ordinary worker would execute their
// tasks without the faults, and their compressed recovery windows would declare
// it lost.
func TestExperimentsShareADatabaseWithoutTouchingEachOther(t *testing.T) {
	b := newBench(t, twoSteps)
	ctx := context.Background()

	slow := b.command("worker", "--concurrency", "4")
	// Heartbeats at production speed: far slower than an experiment's idea of
	// silence.
	slow.Env = append(slow.Env, "RELAB_LEASE_DURATION=30s", "RELAB_LEASE_RENEW_INTERVAL=10s",
		"RELAB_HEARTBEAT_INTERVAL=5s")
	if err := slow.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = slow.Process.Kill(); _ = slow.Wait() })
	ordinary, err := b.Engine.CreateRun(ctx, b.wf, b.def, engine.CreateRunOptions{})
	if err != nil {
		t.Fatal(err)
	}

	outcomes := make([]*lab.Outcome, 2)
	var wg sync.WaitGroup
	for i, task := range []string{"import", "summary"} {
		scenario := crash(t, task)
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, err := b.Run(ctx, lab.Experiment{
				Workflow: b.wf, Definition: b.def, Scenario: scenario, Workers: 2, Timeout: time.Minute,
			})
			if err != nil {
				t.Errorf("experiment on %s: %v", task, err)
				return
			}
			outcomes[i] = out
		}()
	}
	wg.Wait()
	if t.Failed() {
		return
	}

	workers, err := b.Engine.ListWorkers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	boundTo := map[uuid.UUID]uuid.UUID{}
	for _, w := range workers {
		if w.RunID == nil {
			if w.Status != engine.WorkerHealthy {
				t.Errorf("the ordinary worker is %s; an experiment's sweep reached outside it", w.Status)
			}
			continue
		}
		boundTo[w.ID] = *w.RunID
		if w.Status == engine.WorkerHealthy {
			t.Errorf("worker %s is still HEALTHY after its experiment ended", w.ID)
		}
	}
	for _, out := range outcomes {
		if !out.Report.Passed {
			t.Errorf("an experiment failed: %+v", out.Report.Failures())
		}
		events, err := b.Engine.Events(ctx, out.RunID)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range events {
			if e.WorkerID != nil && boundTo[*e.WorkerID] != out.RunID {
				t.Errorf("seq %d %s of run %s came from a worker that is not its own", e.Seq, e.Type, out.RunID)
			}
		}
	}
	run, err := b.Engine.RunByID(ctx, ordinary.ID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != engine.RunSucceeded {
		t.Errorf("the ordinary run is %s; the ordinary worker should have finished it", run.Status)
	}
}

// TestWorkersThatCannotRunAreReported: they used to be restarted for as long as
// the timeout allowed, and the failure then reported was the timeout.
func TestWorkersThatCannotRunAreReported(t *testing.T) {
	b := newBench(t, twoSteps)
	b.Worker = func(uuid.UUID, string) *exec.Cmd { return b.command("worker", "--no-such-flag") }
	started := time.Now()
	_, err := b.Run(context.Background(), lab.Experiment{
		Workflow: b.wf, Definition: b.def, Scenario: crash(t, "import"), Workers: 1, Timeout: 2 * time.Minute,
	})
	if err == nil || !strings.Contains(err.Error(), "no-such-flag") {
		t.Fatalf("the error does not quote what the workers said: %v", err)
	}
	if took := time.Since(started); took > time.Minute {
		t.Errorf("it took %s to give up", took)
	}
}

// TestAnExperimentThatRunsOutOfTimeIsClosed: whatever it leaves claimable is
// work nobody wants done.
func TestAnExperimentThatRunsOutOfTimeIsClosed(t *testing.T) {
	b := newBench(t, slowPipeline)
	out, err := b.Run(context.Background(), lab.Experiment{
		Workflow: b.wf, Definition: b.def, Workers: 1, Timeout: 700 * time.Millisecond,
		Scenario: crash(t, "crunch"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !out.TimedOut || out.Report.Passed {
		t.Fatalf("timed out=%v passed=%v, want a timeout that did not pass", out.TimedOut, out.Report.Passed)
	}
	run, err := b.Engine.RunByID(context.Background(), out.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != engine.RunCancelled {
		t.Errorf("the run was left %s", run.Status)
	}
}

// TestFinishingLateIsNotFinishing lets a worker complete the run in the grace it
// is given to leave after the time is up. That is after the time was up.
func TestFinishingLateIsNotFinishing(t *testing.T) {
	b := newBench(t, `
name: late
version: 1
steps:
  - {name: crunch, handler: slow_step}
`)
	sc, err := fault.Build(fault.Scenario{Name: "late", Seed: 1, Assert: fault.Assertions{RunStatus: "SUCCEEDED"}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// The limit has to fall while the task is running, and how long a worker
	// takes to get to it depends on the machine, so several are tried.
	inner := b.Worker
	b.Worker = func(run uuid.UUID, scenario string) *exec.Cmd {
		cmd := inner(run, scenario)
		cmd.Env = append(cmd.Env, "RELAB_SLOW_STEP_DURATION=1500ms")
		return cmd
	}
	for _, limit := range []time.Duration{time.Second, 1500 * time.Millisecond, 2 * time.Second} {
		out, err := b.Run(ctx, lab.Experiment{
			Workflow: b.wf, Definition: b.def, Scenario: sc, Workers: 1, Timeout: limit,
		})
		if err != nil {
			t.Fatal(err)
		}
		run, err := b.Engine.RunByID(ctx, out.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if took := run.CompletedAt.Sub(run.CreatedAt); took < limit+50*time.Millisecond {
			continue
		}
		if !out.TimedOut || out.Report.Passed {
			t.Errorf("limit %s: the run ended %s after %s, and timed out=%v passed=%v", limit, run.Status,
				run.CompletedAt.Sub(run.CreatedAt), out.TimedOut, out.Report.Passed)
		}
		if run.Status == engine.RunSucceeded {
			if !slices.Equal(out.Unfinished, []string{"crunch"}) {
				t.Errorf("%v were unfinished when the time was up, want what the workers finished after it", out.Unfinished)
			}
			return // it did finish late, which is the case this is about
		}
	}
	t.Error("no run finished in the grace period; the limits above no longer fit")
}

// TestWorkersDoNotOutliveWhoeverStartedThem kills the process driving an
// experiment, which is what `go test -timeout` amounts to. Its workers are in
// process groups of their own and would otherwise poll for ever.
//
// The scenario must not kill a worker itself. Nobody is left to notice that one
// did not say goodbye, so its row would stay HEALTHY and look like a survivor.
func TestWorkersDoNotOutliveWhoeverStartedThem(t *testing.T) {
	b := newBench(t, slowPipeline)
	ctx := context.Background()
	dir := t.TempDir()
	workflowFile, scenarioFile := filepath.Join(dir, "w.yaml"), filepath.Join(dir, "s.yaml")
	if err := os.WriteFile(workflowFile, []byte(slowPipeline), 0o600); err != nil {
		t.Fatal(err)
	}
	scenario := `
name: slow-start
seed: 1
faults:
  - {type: latency, at: after-task-start, target: {task: crunch}, params: {duration: 3s}}
assert: {run_status: SUCCEEDED}
`
	if err := os.WriteFile(scenarioFile, []byte(scenario), 0o600); err != nil {
		t.Fatal(err)
	}
	driver := b.command("test", workflowFile, "--scenario", scenarioFile, "--workers", "2")
	// Everything a worker logs once the driver is gone goes to a broken pipe,
	// which must not be what ends it.
	driver.Env = append(driver.Env, "RELAB_LOG_LEVEL=debug")
	if err := driver.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = driver.Process.Kill(); _ = driver.Wait() })

	var workers []engine.Worker
	count := func(status engine.WorkerStatus) int {
		t.Helper()
		var err error
		if workers, err = b.Engine.ListWorkers(ctx); err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, w := range workers {
			if w.Status == status {
				n++
			}
		}
		return n
	}
	theRun := func() engine.Run {
		t.Helper()
		runs, err := b.Engine.ListRuns(ctx, engine.ListRunsOptions{})
		if err != nil || len(runs) != 1 {
			t.Fatalf("%d runs: %v", len(runs), err)
		}
		return runs[0]
	}
	await := func(what string, done func() bool) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); !done(); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s did not happen; the workers are %+v", what, workers)
			}
		}
	}
	// One is in the middle of the task and the other idle.
	await("two workers at work", func() bool {
		return count(engine.WorkerHealthy) == 2 && theRun().Status == engine.RunRunning
	})
	if err := driver.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = driver.Wait()
	// STOPPED is a worker's own goodbye; nothing else writes it.
	await("the workers leaving", func() bool { return count(engine.WorkerStopped) == 2 })
	await("the run being closed", func() bool { return theRun().Status == engine.RunCancelled })
}
