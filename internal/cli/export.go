package cli

import (
	"context"
	"fmt"
	"runtime"
	"runtime/debug"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/alexou8/relab/internal/api"
	"github.com/alexou8/relab/internal/config"
	"github.com/alexou8/relab/internal/engine"
	"github.com/alexou8/relab/internal/event"
	"github.com/alexou8/relab/internal/proc"
)

// Snapshot is a self-contained copy of what the read API would serve for a set
// of runs.
//
// It exists so the dashboard can be deployed somewhere that cannot reach a
// control plane — a static hosting platform — and still show a real run rather
// than an invented one. The shapes are the engine's own types, so a snapshot
// and a live API are the same thing to a reader; nothing in the dashboard gets
// a second code path it could quietly diverge on.
type Snapshot struct {
	Provenance
	Note string `json:"note,omitempty"`

	Runs    []SnapshotRun   `json:"runs"`
	Workers []engine.Worker `json:"workers"`
	Stats   engine.Stats    `json:"stats"`
}

// Provenance says when a recording was made and by what. One presented without
// it is indistinguishable from a fabrication.
type Provenance struct {
	RecordedAt time.Time `json:"recorded_at"`
	Version    string    `json:"relab_version"`
	// Commit is the full revision the binary was built from, and Modified
	// whether the checkout had uncommitted changes. Both come from the build
	// itself, so they cannot be claimed by whoever runs the export.
	Commit   string `json:"commit,omitempty"`
	Modified bool   `json:"modified,omitempty"`
	// Platform and KillMethod say what a worker-crash fault was on this machine.
	Platform   string `json:"platform"`
	KillMethod string `json:"kill_method"`
}

func provenance(version string) Provenance {
	p := Provenance{
		RecordedAt: time.Now().UTC(), Version: version,
		Platform: runtime.GOOS + "/" + runtime.GOARCH, KillMethod: proc.KillMethod,
	}
	p.Commit, p.Modified = buildRevision()
	return p
}

// SnapshotRun carries one run with everything the run detail page reads.
type SnapshotRun struct {
	Run    engine.Run    `json:"run"`
	Tasks  []engine.Task `json:"tasks"`
	Events []event.Event `json:"events"`
	// Effects is what the run did outside the journal: every measured effect
	// execution, and the charges the payment stand-in counted.
	Effects api.RunEffects `json:"effects"`
}

func newExportCmd(g *global, version string) *cobra.Command {
	var (
		limit int
		note  string
	)
	cmd := &cobra.Command{
		Use:   "export [run-id...]",
		Short: "Write a JSON snapshot of recorded runs to stdout",
		Long: "Exports runs, their tasks, their complete event journals, the worker table and\n" +
			"the aggregate counters as one JSON document, in exactly the shapes the read API\n" +
			"serves.\n\n" +
			"With no run ids it exports the most recent runs and every worker. With run ids it\n" +
			"exports those runs and the workers that appear in their journals. The counters are\n" +
			"the whole database's either way.\n\n" +
			"The output is a recording: it is what the database held at the moment of export, and\n" +
			"nothing reduces or summarises it on the way out, so a snapshot replays through the\n" +
			"same reducer the live journal does.",
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			db, err := g.openDB(ctx)
			if err != nil {
				return err
			}
			defer db.Close()

			timing, err := config.TimingFromEnv()
			if err != nil {
				return err
			}
			eng, err := engine.New(db, engine.Options{Timing: timing, Logger: newLogger()})
			if err != nil {
				return err
			}

			ids, err := exportIDs(ctx, eng, args, limit)
			if err != nil {
				return err
			}

			snapshot := Snapshot{
				Provenance: provenance(version),
				Note:       note,
				Runs:       make([]SnapshotRun, 0, len(ids)),
			}
			for _, id := range ids {
				run, err := eng.RunByID(ctx, id)
				if err != nil {
					return fmt.Errorf("export run %s: %w", id, err)
				}
				tasks, err := eng.Tasks(ctx, id)
				if err != nil {
					return fmt.Errorf("export tasks for run %s: %w", id, err)
				}
				events, err := eng.Events(ctx, id)
				if err != nil {
					return fmt.Errorf("export events for run %s: %w", id, err)
				}
				effects, err := api.LoadRunEffects(ctx, db, id, maxExportedEffects)
				if err != nil {
					return fmt.Errorf("export effects for run %s: %w", id, err)
				}
				if effects.HasMore {
					// A recording with some of its effects missing would show a
					// lower count than happened, with nothing to say so.
					return fmt.Errorf("run %s performed more than %d effects, which export does not write",
						id, maxExportedEffects)
				}
				snapshot.Runs = append(snapshot.Runs,
					SnapshotRun{Run: run, Tasks: tasks, Events: events, Effects: effects})
			}

			if snapshot.Workers, err = eng.ListWorkers(ctx); err != nil {
				return err
			}
			if len(args) > 0 {
				snapshot.Workers = workersOf(snapshot.Runs, snapshot.Workers)
			}
			if snapshot.Stats, err = eng.Stats(ctx); err != nil {
				return err
			}
			return writeJSON(cmd, snapshot)
		},
	}
	cmd.Flags().IntVar(&limit, "limit", 20, "how many recent runs to export when no ids are given")
	cmd.Flags().StringVar(&note, "note", "",
		"one line recorded in the snapshot saying what it is a recording of")
	return cmd
}

// workersOf keeps the workers that appear in the journals of some runs.
func workersOf(runs []SnapshotRun, all []engine.Worker) []engine.Worker {
	seen := map[uuid.UUID]bool{}
	for _, run := range runs {
		for _, e := range run.Events {
			if e.WorkerID != nil {
				seen[*e.WorkerID] = true
			}
		}
	}
	kept := make([]engine.Worker, 0, len(seen))
	for _, w := range all {
		if seen[w.ID] {
			kept = append(kept, w)
		}
	}
	return kept
}

// maxExportedEffects bounds what one run contributes to a snapshot.
const maxExportedEffects = 10_000

// buildRevision reports the commit this binary was built from, as the Go
// toolchain stamped it.
func buildRevision() (commit string, modified bool) {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "", false
	}
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			commit = s.Value
		case "vcs.modified":
			modified = s.Value == "true"
		}
	}
	return commit, modified
}

// exportIDs resolves the run ids to export, either from the arguments or from
// the most recent runs.
func exportIDs(ctx context.Context, eng *engine.Engine, args []string, limit int) ([]uuid.UUID, error) {
	if len(args) > 0 {
		ids := make([]uuid.UUID, 0, len(args))
		for _, raw := range args {
			id, err := uuid.Parse(raw)
			if err != nil {
				return nil, fmt.Errorf("%q is not a run id: %w", raw, err)
			}
			ids = append(ids, id)
		}
		return ids, nil
	}
	runs, err := eng.ListRuns(ctx, engine.ListRunsOptions{Limit: limit})
	if err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, 0, len(runs))
	for _, run := range runs {
		ids = append(ids, run.ID)
	}
	return ids, nil
}
