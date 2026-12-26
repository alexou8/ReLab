package process

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/alexou8/relab/internal/config"
	"github.com/alexou8/relab/internal/testsupport"
)

// explored is the part of `relab explore --json` a consumer relies on.
type explored struct {
	Complete bool                      `json:"complete"`
	Runs     int                       `json:"runs"`
	Counts   map[string]map[string]int `json:"counts"`
	Points   []struct {
		Points []struct {
			Task string `json:"task"`
			Kind string `json:"kind"`
		} `json:"points"`
		Verdict string `json:"verdict"`
	} `json:"points"`
	Failures []struct {
		Verdict  string   `json:"verdict"`
		Faults   []string `json:"faults"`
		Scenario string   `json:"scenario"`
	} `json:"failures"`
	NotCovered []string `json:"not_covered"`
	KillMethod string   `json:"kill_method"`
}

// relab runs the built binary and returns what it printed and exited with.
func relab(t *testing.T, binary, dsn string, args ...string) (stdout []byte, code int) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), binary, args...)
	cmd.Dir = testsupport.ModuleRoot(t)
	cmd.Env = append(os.Environ(), config.EnvDSN+"="+dsn)
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatalf("relab %v: %v", args, err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("relab %v exited %d\n%s%s", args, cmd.ProcessState.ExitCode(), &out, &stderr)
		}
	})
	return out.Bytes(), cmd.ProcessState.ExitCode()
}

// TestExploreTellsThreeWorkflowsApart is the whole feature on the three
// versions of one payment: recorded in the ledger, not recorded at all, and
// deduplicated by the provider. Real workers die in every run.
func TestExploreTellsThreeWorkflowsApart(t *testing.T) {
	binary := testsupport.BuildRelab(t)
	explore := func(t *testing.T, workflow, out string, more ...string) (explored, int, string) {
		db := testsupport.DB(t)
		dsn := testsupport.DatabaseDSN(t, db)
		raw, code := relab(t, binary, dsn, append([]string{"explore", "examples/" + workflow,
			"--no-pairs", "--parallel", "3", "--out", out, "--json"}, more...)...)
		var got explored
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("the output is not JSON: %v\n%s", err, raw)
		}
		if len(got.NotCovered) == 0 {
			t.Error("the result does not say what it did not cover")
		}
		if got.KillMethod == "" {
			t.Error("the result does not say what a crash was")
		}
		return got, code, dsn
	}
	verdicts := func(got explored, verdict string) (kinds []string) {
		for _, p := range got.Points {
			if p.Verdict == verdict {
				kinds = append(kinds, p.Points[0].Task+" "+p.Points[0].Kind)
			}
		}
		return kinds
	}

	t.Run("protected", func(t *testing.T) {
		t.Parallel()
		got, code, _ := explore(t, "effectful.yaml", t.TempDir())
		hazards := verdicts(got, "hazard")
		if code != 0 || !got.Complete || len(got.Failures) != 0 ||
			len(hazards) != 1 || hazards[0] != "charge before-record" {
			t.Errorf("exit %d, hazards %v, %+v; want only the known window", code, hazards, got.Counts)
		}
	})
	t.Run("protected and strict", func(t *testing.T) {
		t.Parallel()
		if _, code, _ := explore(t, "effectful.yaml", t.TempDir(), "--strict"); code != 1 {
			t.Errorf("exit %d; --strict fails on a hazard", code)
		}
	})
	t.Run("deduplicated downstream", func(t *testing.T) {
		t.Parallel()
		got, code, _ := explore(t, "effectful-keyed.yaml", t.TempDir())
		if code != 0 || !got.Complete || got.Counts["points"]["pass"] != len(got.Points) {
			t.Errorf("exit %d, %+v; an idempotency key closes the window", code, got.Counts)
		}
	})
	t.Run("unprotected", func(t *testing.T) {
		t.Parallel()
		out := t.TempDir()
		got, code, dsn := explore(t, "effectful-unprotected.yaml", out)
		if code != 1 || len(got.Failures) != 3 {
			t.Fatalf("exit %d with %d failures, want 1 with 3", code, len(got.Failures))
		}
		for _, f := range got.Failures {
			if f.Verdict != "fail" || len(f.Faults) != 1 {
				t.Errorf("%+v is not one fault that always breaks it", f)
			}
		}
		// What was written is not a description of the failure but the failure.
		if _, code := relab(t, binary, dsn, "test", "examples/effectful-unprotected.yaml",
			"--scenario", got.Failures[0].Scenario); code != 1 {
			t.Errorf("the scenario it wrote exits %d against the same workflow, want 1", code)
		}
		if _, code := relab(t, binary, dsn, "test", "examples/effectful-keyed.yaml",
			"--scenario", got.Failures[0].Scenario); code != 0 {
			t.Errorf("the scenario it wrote exits %d once the charge is keyed, want 0", code)
		}

		noisy := filepath.Join(t.TempDir(), "noisy.yaml")
		if err := os.WriteFile(noisy, []byte(`name: noisy
seed: 1
faults:
  - {type: worker-crash, target: {task: import, attempt: 1}, at: after-task-start}
  - {type: worker-crash, target: {task: charge, attempt: 1}, at: before-task-ack}
  - {type: worker-crash, target: {task: report, attempt: 1}, at: after-task-lease}
assert: {run_status: SUCCEEDED}
`), 0o600); err != nil {
			t.Fatal(err)
		}
		raw, code := relab(t, binary, dsn, "explore", "examples/effectful-unprotected.yaml",
			"--minimize", noisy, "--out", out, "--json")
		var minimized struct {
			Failure struct {
				Faults []string `json:"faults"`
			} `json:"failure"`
		}
		if err := json.Unmarshal(raw, &minimized); err != nil {
			t.Fatal(err)
		}
		if code != 1 || len(minimized.Failure.Faults) != 1 {
			t.Errorf("exit %d, reduced to %v; want the crash after the charge alone", code, minimized.Failure.Faults)
		}
	})
}

// TestExploreSaysWhenItDidNotFinish: exit 1 means the workflow broke, so
// nothing else may use it.
func TestExploreSaysWhenItDidNotFinish(t *testing.T) {
	binary := testsupport.BuildRelab(t)
	dsn := testsupport.DatabaseDSN(t, testsupport.DB(t))
	if _, code := relab(t, binary, dsn, "explore", "examples/effectful.yaml", "--max-runs", "2",
		"--out", t.TempDir()); code != 2 {
		t.Errorf("exit %d with most points untried, want 2", code)
	}
	if _, code := relab(t, binary, dsn, "explore", "no-such-workflow"); code != 2 {
		t.Errorf("exit %d for a workflow that does not exist, want 2", code)
	}
}
