package cli

import (
	"bytes"
	"testing"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/engine"
	"github.com/alexou8/relab/internal/event"
)

func TestVersionIsPrintedOnStandardOutput(t *testing.T) {
	for want, g := range map[string]*global{
		"relab version v0.1.0\n":     {},
		"{\"version\":\"v0.1.0\"}\n": {json: true},
	} {
		var stdout, stderr bytes.Buffer
		cmd := newVersionCmd(g, "v0.1.0")
		cmd.SetOut(&stdout)
		cmd.SetErr(&stderr)
		cmd.SetArgs(nil)
		if err := cmd.Execute(); err != nil || stdout.String() != want || stderr.Len() != 0 {
			t.Errorf("printed %q and %q (%v), want %q", stdout.String(), stderr.String(), err, want)
		}
	}
}

// TestExportingSomeRunsBringsOnlyTheirWorkers: a database that has been explored
// holds hundreds of dead workers, and none of the others belong in the file.
func TestExportingSomeRunsBringsOnlyTheirWorkers(t *testing.T) {
	mine, other := uuid.New(), uuid.New()
	runs := []SnapshotRun{{Events: []event.Event{{Seq: 1}, {Seq: 2, WorkerID: &mine}, {Seq: 3, WorkerID: &mine}}}}
	got := workersOf(runs, []engine.Worker{{ID: other}, {ID: mine}})
	if len(got) != 1 || got[0].ID != mine {
		t.Errorf("exported %v, want only %s", got, mine)
	}
}
