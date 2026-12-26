package scenarios

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"slices"
	"testing"
	"time"

	"github.com/alexou8/relab/internal/engine"
	"github.com/alexou8/relab/internal/testsupport"
)

// TestDemoShowsTwoOutcomes runs the experiment the README opens with, through
// the command a visitor runs. The charges come from the payment stand-in and the
// duplicates from ReLab's own measurement, so the two are checked against each
// other and not only against the expected numbers.
func TestDemoShowsTwoOutcomes(t *testing.T) {
	if testing.Short() {
		t.Skip("the demo spawns processes and waits on lease expiry; skipped in -short")
	}
	db := testsupport.DB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	cmd := exec.CommandContext(ctx, testsupport.BuildRelab(t), "--json", "demo", "--timeout", "60s")
	cmd.Env = append(append(os.Environ(), timingEnv...), "RELAB_DSN="+testsupport.DatabaseDSN(t, db))
	cmd.Stderr = &testWriter{t: t}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("relab demo failed: %v\n%s", err, out)
	}
	var outcomes map[string]struct {
		Charges int    `json:"charges"`
		Report  report `json:"report"`
	}
	if err := json.Unmarshal(out, &outcomes); err != nil {
		t.Fatalf("decode the demo's output: %v\n%s", err, out)
	}

	for name, want := range map[string]struct {
		charges int
		passed  bool
		// fails are the assertions that do not hold, and no others.
		fails []string
	}{
		"protected":   {charges: 1, passed: true},
		"unprotected": {charges: 2, passed: false, fails: []string{"duplicate_effects"}},
	} {
		got, ok := outcomes[name]
		if !ok {
			t.Errorf("the demo reported no %s run", name)
			continue
		}
		if got.Charges != want.charges {
			t.Errorf("%s: the payment stand-in saw %d charges, want %d", name, got.Charges, want.charges)
		}
		if got.Report.DuplicateEffects != got.Charges-1 {
			t.Errorf("%s: ReLab measured %d duplicates and the stand-in saw %d charges: the two "+
				"instruments disagree", name, got.Report.DuplicateEffects, got.Charges)
		}
		if got.Report.Passed != want.passed {
			t.Errorf("%s: assertions passed=%v, want %v: %+v", name, got.Report.Passed, want.passed,
				got.Report.Results)
		}
		var failed []string
		for _, result := range got.Report.Results {
			if !result.Passed {
				failed = append(failed, result.Name)
			}
		}
		if !slices.Equal(failed, want.fails) || len(got.Report.Results) == 0 {
			t.Errorf("%s: of %d assertions %v failed, want exactly %v", name, len(got.Report.Results), failed, want.fails)
		}
		if got.Report.FinalState != "SUCCEEDED" {
			t.Errorf("%s: the run ended %s; the experiment is about two runs that both succeed",
				name, got.Report.FinalState)
		}
	}

	// The dashboard compares the two runs by what they have in common.
	eng, err := engine.New(db, engine.Options{})
	if err != nil {
		t.Fatal(err)
	}
	runs, err := eng.ListRuns(ctx, engine.ListRunsOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 || runs[0].CorrelationID == "" || runs[0].CorrelationID != runs[1].CorrelationID {
		t.Errorf("the demo's runs cannot be told to belong together: %+v", runs)
	}
}
