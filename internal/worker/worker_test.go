package worker_test

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/config"
	"github.com/alexou8/relab/internal/engine"
	"github.com/alexou8/relab/internal/testsupport"
	"github.com/alexou8/relab/internal/worker"
	"github.com/alexou8/relab/internal/workflow"
	"github.com/alexou8/relab/sdk"
)

// TestALostWorkerStopsAndComesBackAsANewOne declares a working worker lost
// behind its back, which is what happens to one whose machine was suspended. It
// has to stop the task it no longer owns and to be of use again, under an
// identity the coordinator has not written off.
func TestALostWorkerStopsAndComesBackAsANewOne(t *testing.T) {
	db := testsupport.DB(t)
	ctx, stop := context.WithTimeout(context.Background(), 30*time.Second)
	defer stop()
	timing := config.Timing{
		LeaseDuration: time.Second, LeaseRenewInterval: 200 * time.Millisecond,
		HeartbeatInterval: 100 * time.Millisecond, SuspectAfterBeats: 10, LostAfterBeats: 20,
		ReaperInterval: 50 * time.Millisecond, TaskTimeout: 20 * time.Second,
	}
	eng, err := engine.New(db, engine.Options{Timing: timing, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}

	var stopped atomic.Bool
	ran := make(chan uuid.UUID, 10)
	reg := sdk.NewRegistry()
	reg.MustHandle("work", func(ctx context.Context, tc *sdk.TaskContext) (any, error) {
		ran <- tc.WorkerID
		if tc.Attempt > 1 {
			return "done", nil
		}
		<-ctx.Done()
		stopped.Store(true)
		return nil, ctx.Err()
	})
	def, err := workflow.Parse([]byte("name: lost\nversion: 1\nsteps:\n  - {name: work, handler: work}\n"), reg.Set())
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

	serving, leave := context.WithCancel(ctx)
	served := make(chan error, 1)
	go func() {
		served <- worker.Serve(serving, eng, reg, worker.Options{
			Concurrency: 1, PollInterval: 20 * time.Millisecond, Logger: slog.New(slog.DiscardHandler),
		})
	}()
	first := <-ran
	if _, err := db.Conn().Exec(ctx, `UPDATE workers SET status = 'LOST' WHERE id = $1`, first); err != nil {
		t.Fatal(err)
	}
	go func() { _ = engine.NewCoordinator(eng, slog.New(slog.DiscardHandler)).Run(serving) }()

	select {
	case second := <-ran:
		if second == first {
			t.Error("the lost worker executed another attempt under its old identity")
		}
		if !stopped.Load() {
			t.Error("the first attempt was still running when the second started")
		}
	case <-ctx.Done():
		t.Fatal("the process never executed anything again")
	}
	for {
		got, err := eng.RunByID(ctx, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status.Terminal() {
			if got.Status != engine.RunSucceeded {
				t.Errorf("the run ended %s", got.Status)
			}
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	leave()
	if err := <-served; err != nil {
		t.Errorf("Serve returned %v after a clean shutdown", err)
	}
}
