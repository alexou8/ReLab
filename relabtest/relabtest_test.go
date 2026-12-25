package relabtest_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alexou8/relab/relabtest"
	"github.com/alexou8/relab/sdk"
)

func registry() (*sdk.Registry, error) {
	reg := sdk.NewRegistry()
	return reg, errors.Join(
		reg.Handle("note", func(ctx context.Context, tc *sdk.TaskContext) (any, error) {
			return tc.DoUnprotected(ctx, "note", func(context.Context) (any, error) {
				return os.Getenv("RELABTEST_NOTE"), nil
			})
		}),
		reg.Handle("check", func(_ context.Context, tc *sdk.TaskContext) (any, error) {
			var note string
			if err := tc.Input("note", &note); err != nil || note != "from the test" {
				return nil, sdk.Permanent(errors.Join(err, errors.New("the worker did not inherit the environment")))
			}
			return nil, nil
		}),
	)
}

func TestMain(m *testing.M) { relabtest.Main(m, registry) }

const notes = `
name: notes
version: 1
steps:
  - {name: note, handler: note}
  - {name: check, handler: check, depends_on: [note]}
`

func TestExploreReportsWhatBroke(t *testing.T) {
	t.Setenv("RELABTEST_NOTE", "from the test")
	file := filepath.Join(t.TempDir(), "notes.yaml")
	if err := os.WriteFile(file, []byte(notes), 0o600); err != nil {
		t.Fatal(err)
	}
	report := relabtest.Explore(t, file, relabtest.Options{
		SkipPairs: true, AllowBroken: true, Confirm: 1, FailuresDir: t.TempDir(),
		Workers: 3, Timeout: 50 * time.Second,
	})
	// After the effect, after the handler, and delivered twice.
	if len(report.Failures) != 3 || !report.Complete {
		t.Errorf("%d failures, complete=%v; want the 3 ways to write the note twice",
			len(report.Failures), report.Complete)
	}
	for _, f := range report.Failures {
		written, err := os.ReadFile(f.Scenario)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(written), "relabtest.Options{Workers: 3, Timeout: 50*time.Second})\n") {
			t.Errorf("a failure found by 3 workers in 50s does not say so:\n%s", written)
		}
	}
	if first := report.Points[0]; first.Verdict != "pass" || first.Points[0] !=
		(relabtest.Point{Task: "note", Attempt: 1, Kind: "after-claim"}) {
		t.Errorf("the first point is %+v", first)
	}
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	var same struct {
		NotCovered []string `json:"not_covered"`
	}
	if err := json.Unmarshal(raw, &same); err != nil || len(same.NotCovered) == 0 {
		t.Errorf("the JSON is not what the command prints: %v\n%s", err, raw)
	}
}
