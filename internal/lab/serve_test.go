package lab_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/config"
	"github.com/alexou8/relab/internal/engine"
	"github.com/alexou8/relab/internal/event"
	"github.com/alexou8/relab/internal/lab"
	"github.com/alexou8/relab/internal/store"
	"github.com/alexou8/relab/internal/testsupport"
	"github.com/alexou8/relab/sdk"
)

// This binary is also the worker process of the tests below. A worker that is
// killed, or that kills itself, cannot be a goroutine of the test.
const (
	envWorkerDSN = "RELAB_LAB_TEST_DSN"
	envWorkerRun = "RELAB_LAB_TEST_RUN"
	envNotes     = "RELAB_LAB_TEST_NOTES"
	envDeaf      = "RELAB_LAB_TEST_DEAF"
)

func TestMain(m *testing.M) {
	if dsn := os.Getenv(envWorkerDSN); dsn != "" {
		if err := serveTestWorker(dsn); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func serveTestWorker(dsn string) error {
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
	eng, err := engine.New(db, engine.Options{Timing: timing})
	if err != nil {
		return err
	}
	reg := sdk.NewRegistry()
	reg.MustHandle("work", func(ctx context.Context, tc *sdk.TaskContext) (any, error) {
		<-ctx.Done()
		run, err := eng.RunByID(context.WithoutCancel(ctx), tc.RunID)
		note("cancelled while the run was %s (%v)", run.Status, err)
		_, err = tc.DoUnprotected(context.WithoutCancel(ctx), "charge", func(context.Context) (any, error) {
			note("an effect was performed")
			return "charged", nil
		})
		note("the effect was refused: %v", errors.Is(err, engine.ErrLeaseLost))
		if os.Getenv(envDeaf) != "" {
			select {} // it has heard, and goes on
		}
		return "done", nil
	})
	return lab.ServeWorker(ctx, eng, reg, lab.WorkerSpec{
		RunID: uuid.MustParse(os.Getenv(envWorkerRun)), Concurrency: 1, Version: "test",
	}, slog.New(slog.NewTextHandler(os.Stderr, nil)))
}

func note(format string, args ...any) {
	f, err := os.OpenFile(os.Getenv(envNotes), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		panic(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := fmt.Fprintf(f, format+"\n", args...); err != nil {
		panic(err)
	}
}

// TestAnAbandonedWorkerIsRevokedThenStopped lets go of a worker's leash while
// its handler is running. The run used to be closed only after the handler had
// returned, which left it free to go on having effects, and to succeed.
func TestAnAbandonedWorkerIsRevokedThenStopped(t *testing.T) {
	for name, deaf := range map[string]string{"a handler that stops": "", "a handler that will not": "1"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			l, e := experiment(t, func(context.Context, *sdk.TaskContext) (any, error) { return nil, nil })
			run, err := l.Engine.CreateRun(ctx, e.Workflow, e.Definition, engine.CreateRunOptions{Exclusive: true})
			if err != nil {
				t.Fatal(err)
			}
			notes := filepath.Join(t.TempDir(), "notes")
			timing, err := lab.Timing()
			if err != nil {
				t.Fatal(err)
			}
			self, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(self) //nolint:noctx // killed below if it does not leave
			cmd.Env = append(append(os.Environ(), envWorkerDSN+"="+testsupport.DatabaseDSN(t, l.Engine.DB()),
				envWorkerRun+"="+run.ID.String(), envNotes+"="+notes, envDeaf+"="+deaf,
				"RELAB_LAB_LEASH=1"), timing.Env()...)
			cmd.Stderr = os.Stderr
			leash, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			left := make(chan error, 1)
			go func() { left <- cmd.Wait() }()
			t.Cleanup(func() { _ = cmd.Process.Kill() })

			awaitRunning(t, l.Engine, run.ID)
			abandon(t, leash)
			select {
			case err := <-left:
				if killed := err != nil; killed != (deaf != "") {
					t.Errorf("the process ended with %v", err)
				}
			case <-time.After(15 * time.Second):
				t.Fatal("the worker process is still there")
			}

			final, err := l.Engine.RunByID(ctx, run.ID)
			if err != nil || final.Status != engine.RunCancelled {
				t.Errorf("the run was left %s (%v)", final.Status, err)
			}
			events, err := l.Engine.Events(ctx, run.ID)
			if err != nil {
				t.Fatal(err)
			}
			if last := events[len(events)-1].Type; last != event.RunCancelled || slices.ContainsFunc(events,
				func(e event.Event) bool { return e.Type == event.TaskSucceeded || e.Type == event.TaskFailed }) {
				t.Errorf("the journal ends in %s and has an outcome for the task", last)
			}
			said, err := os.ReadFile(notes) //nolint:gosec // the test's own file
			if err != nil {
				t.Fatal(err)
			}
			if want := "cancelled while the run was CANCELLED (<nil>)\nthe effect was refused: true\n"; string(said) != want {
				t.Errorf("the handler saw:\n%swant:\n%s", strings.TrimSpace(string(said)), want)
			}
		})
	}
}

func awaitRunning(t *testing.T, eng *engine.Engine, runID uuid.UUID) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		tasks, err := eng.Tasks(context.Background(), runID)
		if err != nil {
			t.Fatal(err)
		}
		if tasks[0].Status == engine.TaskRunning {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the task is %s; the worker never started it", tasks[0].Status)
		}
	}
}

func abandon(t *testing.T, leash io.Closer) {
	t.Helper()
	if err := leash.Close(); err != nil {
		t.Fatal(err)
	}
}
