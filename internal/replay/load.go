package replay

import (
	"context"
	"fmt"
	"sort"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/event"
	"github.com/alexou8/relab/internal/store"
)

// Load reads a run's journal and reduces it.
//
// The functions in this file are the only ones in the package that touch the
// database, and they do so before the reducer runs, never during: Reduce stays
// pure.
func Load(ctx context.Context, conn store.Conn, runID uuid.UUID) (*RunState, error) {
	events, err := event.Read(ctx, conn, runID)
	if err != nil {
		return nil, err
	}
	if len(events) == 0 {
		return nil, fmt.Errorf("replay: run %s has no events: %w", runID, store.ErrNotFound)
	}
	return Reduce(runID, events)
}

// AuditRun reconstructs a run and checks the result three ways: that the
// journal describes a possible history, that the state tables agree with it,
// and that the artifacts table does. Everything is read in one snapshot, so a
// run that is still executing is compared against a single moment of itself.
//
// A journal too damaged to reduce is returned as an error, which names the
// sequence number it stopped at.
func AuditRun(ctx context.Context, db *store.DB, runID uuid.UUID) (*RunState, *Report, error) {
	var state *RunState
	report := &Report{}
	err := db.Snapshot(ctx, func(ctx context.Context, tx store.Conn) error {
		events, err := event.Read(ctx, tx, runID)
		if err != nil {
			return err
		}
		if len(events) == 0 {
			return fmt.Errorf("replay: run %s has no events: %w", runID, store.ErrNotFound)
		}
		if state, err = Reduce(runID, events); err != nil {
			return err
		}
		stored, err := readStored(ctx, tx, runID)
		if err != nil {
			return err
		}
		artifacts, err := StoredArtifacts(ctx, tx, runID)
		if err != nil {
			return err
		}
		report.Divergences = append(report.Divergences, Audit(events)...)
		for _, d := range Reconcile(events, state, stored) {
			// Both checks can see that the end is missing. It is one finding.
			if d.Category == CategoryMissingTerminal && report.has(CategoryMissingTerminal) {
				continue
			}
			report.add(d)
		}
		report.Divergences = append(report.Divergences, VerifyArtifacts(state, artifacts)...)
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return state, report, nil
}

// readStored reads the state tables' account of a run.
func readStored(ctx context.Context, conn store.Conn, runID uuid.UUID) (Stored, error) {
	var stored Stored
	if err := conn.QueryRow(ctx, `SELECT status, event_seq FROM runs WHERE id = $1`, runID).
		Scan(&stored.Status, &stored.EventSeq); err != nil {
		return Stored{}, fmt.Errorf("replay: read run %s: %w", runID, store.Classify(err))
	}
	rows, err := conn.Query(ctx, `
		SELECT t.task_name, t.status, t.attempt, t.output_ref,
		       array(SELECT a.attempt FROM task_attempts a WHERE a.task_id = t.id ORDER BY a.attempt)
		FROM tasks t WHERE t.run_id = $1 ORDER BY t.task_name`, runID)
	if err != nil {
		return Stored{}, fmt.Errorf("replay: read tasks of run %s: %w", runID, store.Classify(err))
	}
	defer rows.Close()
	for rows.Next() {
		var t StoredTask
		if err := rows.Scan(&t.Name, &t.Status, &t.Attempt, &t.Output, &t.Attempts); err != nil {
			return Stored{}, fmt.Errorf("replay: scan task: %w", store.Classify(err))
		}
		stored.Tasks = append(stored.Tasks, t)
	}
	if err := rows.Err(); err != nil {
		return Stored{}, fmt.Errorf("replay: read tasks of run %s: %w", runID, store.Classify(err))
	}
	return stored, nil
}

// StoredArtifacts reads the artifacts table for a run.
//
// The artifacts table and the TASK_SUCCEEDED payloads are two records of the
// same fact, written in the same transaction. Comparing them is a genuine
// integrity check rather than a tautology: they can only disagree if a row was
// changed outside ReLab, which is exactly what `--diff` is asked to detect.
func StoredArtifacts(ctx context.Context, conn store.Conn, runID uuid.UUID) (map[string][]Artifact, error) {
	rows, err := conn.Query(ctx, `
		SELECT task_name, name, sha256, size, content_type
		FROM artifacts WHERE run_id = $1 ORDER BY task_name, name`, runID)
	if err != nil {
		return nil, fmt.Errorf("replay: read artifacts of run %s: %w", runID, store.Classify(err))
	}
	defer rows.Close()

	byTask := map[string][]Artifact{}
	for rows.Next() {
		var task string
		var a Artifact
		if err := rows.Scan(&task, &a.Name, &a.SHA256, &a.Size, &a.ContentType); err != nil {
			return nil, fmt.Errorf("replay: scan artifact: %w", store.Classify(err))
		}
		byTask[task] = append(byTask[task], a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("replay: read artifacts of run %s: %w", runID, store.Classify(err))
	}
	return byTask, nil
}

// VerifyArtifacts compares the artifacts the journal describes against the rows
// in the artifacts table, and returns the divergences.
func VerifyArtifacts(state *RunState, stored map[string][]Artifact) []Divergence {
	names := state.TaskNames()
	for name := range stored {
		if _, known := state.Tasks[name]; !known {
			names = append(names, name)
		}
	}
	sort.Strings(names)

	var out []Divergence
	for _, name := range names {
		fromJournal := &TaskState{Name: name}
		if task, known := state.Tasks[name]; known {
			fromJournal.Artifacts = task.Artifacts
		}
		fromTable := &TaskState{Name: name, Artifacts: stored[name]}
		report := &Report{}
		compareArtifacts(report, name, fromJournal, fromTable)
		for i := range report.Divergences {
			report.Divergences[i].Detail = "the event journal and the artifacts table disagree; " +
				"they are written in one transaction, so a row has been changed outside ReLab"
		}
		out = append(out, report.Divergences...)
	}
	return out
}
