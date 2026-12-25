package relabtest

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"testing"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/config"
	"github.com/alexou8/relab/internal/engine"
	"github.com/alexou8/relab/internal/lab"
	"github.com/alexou8/relab/internal/store"
	"github.com/alexou8/relab/sdk"
)

// What turns the test binary into a worker.
const (
	envWorkerRun      = "RELAB_TEST_WORKER_RUN"
	envWorkerScenario = "RELAB_TEST_WORKER_SCENARIO"
)

// handlers is set by Main. Nothing starts a worker process without it: a test
// binary that does not hand control to Main would run its tests again in every
// worker, each starting workers of its own.
var handlers func() (*sdk.Registry, error)

// Main runs a package's tests, and is what lets them start workers. Call it
// first thing in TestMain:
//
//	func TestMain(m *testing.M) { relabtest.Main(m, registry) }
//
// In a worker process, which is this same binary started again, it executes one
// run's tasks with the handlers from registry and does not return. Otherwise it
// runs the tests and returns once they are done.
//
// registry is called in every process, so it must not depend on anything a test
// set up in memory.
func Main(m *testing.M, registry func() (*sdk.Registry, error)) {
	if run := os.Getenv(envWorkerRun); run != "" {
		if err := serve(run, registry); err != nil {
			fmt.Fprintln(os.Stderr, "relabtest worker:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	handlers = registry
	m.Run()
}

func serve(run string, registry func() (*sdk.Registry, error)) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	runID, err := uuid.Parse(run)
	if err != nil {
		return fmt.Errorf("%s is not a run id: %w", envWorkerRun, err)
	}
	reg, err := registry()
	if err != nil {
		return fmt.Errorf("build the registry: %w", err)
	}
	dsn, err := config.DSN("")
	if err != nil {
		return err
	}
	db, err := store.Open(ctx, store.DefaultConfig(dsn))
	if err != nil {
		return err
	}
	defer db.Close()
	timing, err := config.TimingFromEnv()
	if err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	eng, err := engine.New(db, engine.Options{Timing: timing, Logger: log})
	if err != nil {
		return err
	}
	return lab.ServeWorker(ctx, eng, reg, lab.WorkerSpec{
		RunID: runID, ScenarioPath: os.Getenv(envWorkerScenario), Concurrency: 1, Version: "relabtest",
	}, log)
}

// workerCommand starts this test binary as a worker. The connection string goes
// through the environment and never the command line, where every user of the
// machine could read it.
func workerCommand(self, dsn string, timing config.Timing) lab.WorkerCommand {
	return func(runID uuid.UUID, scenarioPath string) *exec.Cmd {
		cmd := exec.Command(self) //nolint:noctx // the lab stops it
		// Read now and not earlier, so t.Setenv reaches the handlers.
		cmd.Env = append(os.Environ(), config.EnvDSN+"="+dsn,
			envWorkerRun+"="+runID.String(), envWorkerScenario+"="+scenarioPath)
		cmd.Env = append(cmd.Env, timing.Env()...)
		return cmd
	}
}
