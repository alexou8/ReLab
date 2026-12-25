// Package scenarios runs every file in examples/scenarios as a regression
// suite.
//
// The corpus is discovered from the directory rather than listed here, so a
// scenario added to the repository is a scenario that runs in CI. A corpus that
// has to be registered in two places is a corpus that quietly stops covering
// the newest cases.
package scenarios

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/assert"
	"github.com/alexou8/relab/internal/effect"
	"github.com/alexou8/relab/internal/fault"
	"github.com/alexou8/relab/internal/replay"
	"github.com/alexou8/relab/internal/testsupport"
)

// compressed recovery windows, so the suite observes real lease expiry without
// spending thirty seconds per scenario.
var timingEnv = []string{
	"RELAB_LEASE_DURATION=2s",
	"RELAB_LEASE_RENEW_INTERVAL=500ms",
	"RELAB_HEARTBEAT_INTERVAL=300ms",
	"RELAB_REAPER_INTERVAL=200ms",
	"RELAB_LOG_LEVEL=error",
}

// defaultWorkflow is used by a scenario that does not name one. Most scenarios
// exercise the shipped pipeline; a scenario targeting a task only some other
// workflow has says so with `workflow:`.
const defaultWorkflow = "examples/data-pipeline.yaml"

func TestScenarioCorpus(t *testing.T) {
	if testing.Short() {
		t.Skip("the scenario corpus spawns processes and waits on lease expiry; skipped in -short")
	}

	// Everything is resolved from the module root rather than from the test's
	// working directory, so the suite does not depend on where it is run from.
	repoRoot := testsupport.ModuleRoot(t)

	files, err := filepath.Glob(filepath.Join(repoRoot, "examples", "scenarios", "*.yaml"))
	if err != nil {
		t.Fatalf("find scenarios: %v", err)
	}
	if len(files) == 0 {
		t.Fatal("no scenarios found; the corpus is the regression suite and must not be empty")
	}

	binary := testsupport.BuildRelab(t)

	for _, file := range files {
		t.Run(strings.TrimSuffix(filepath.Base(file), ".yaml"), func(t *testing.T) {
			// Each scenario gets its own database, so one scenario's runs
			// cannot be claimed by another's workers.
			db := testsupport.DB(t)
			dsn := testsupport.DatabaseDSN(t, db)

			scenario, err := fault.LoadScenario(file)
			if err != nil {
				t.Fatalf("load scenario: %v", err)
			}
			if !scenario.Deterministic() {
				t.Fatalf("scenario %q uses probability-driven faults; a corpus entry that passes "+
					"or fails by luck is not a regression test", scenario.Name)
			}

			// A scenario's `workflow:` field is relative to the module root, so
			// it reads the same in a file as it does on a command line.
			workflowFile := filepath.Join(repoRoot, defaultWorkflow)
			if scenario.Workflow != "" {
				workflowFile = filepath.Join(repoRoot, scenario.Workflow)
			}

			report := runScenario(t, binary, dsn, file, workflowFile)
			if len(scenario.ExpectFailures) > 0 {
				// A control. It has to fail, in exactly the way it declares:
				// accepting "it failed somehow", or noticing nothing when it
				// passes, would let the assertion it guards rot.
				assertFailedAsDeclared(t, scenario, report)
			} else if !report.Passed {
				t.Fatalf("scenario %s failed its assertions: %+v", report.Scenario, report.Results)
			}
			t.Logf("%s: recovery %dms, retries %d, lost %d, duplicates %d, faults %d, final %s",
				report.Scenario, report.RecoveryTimeMS, report.Retries, report.LostTasks,
				report.DuplicateEffects, report.FaultsInjected, report.FinalState)
		})
	}
}

// report mirrors assert.Report's JSON, decoded from the command's output rather
// than obtained by calling into the package. The corpus tests the command a CI
// pipeline actually runs, including its exit code.
type report struct {
	Scenario         string `json:"scenario"`
	Passed           bool   `json:"passed"`
	FailedAsDeclared bool   `json:"failed_as_declared"`
	RecoveryTimeMS   int64  `json:"recovery_time_ms"`
	Retries          int    `json:"retries"`
	LostTasks        int    `json:"lost_tasks"`
	DuplicateEffects int    `json:"duplicate_effects"`
	FaultsInjected   int    `json:"faults_injected"`
	FinalState       string `json:"final_state"`
	Results          []struct {
		Name     string `json:"name"`
		Passed   bool   `json:"passed"`
		Expected string `json:"expected"`
		Actual   string `json:"actual"`
	} `json:"results"`
}

func runScenario(t *testing.T, binary, dsn, scenarioFile, workflowFile string) report {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	cmd := exec.CommandContext(ctx, binary, "--json", "test", workflowFile,
		"--scenario", scenarioFile, "--timeout", "60s")
	cmd.Env = append(append(os.Environ(), timingEnv...), "RELAB_DSN="+dsn)
	cmd.Stderr = &testWriter{t: t}

	out, err := cmd.Output()
	// A non-zero exit means the assertions failed, which the decoded report
	// explains. It is not itself a test failure to report separately.
	if err != nil && len(out) == 0 {
		t.Fatalf("relab test produced no output: %v", err)
	}

	var r report
	if decodeErr := json.Unmarshal(out, &r); decodeErr != nil {
		t.Fatalf("could not decode the report (%v); output was:\n%s", decodeErr, out)
	}
	// Exit code and report must agree, or CI would pass on a failing scenario.
	if r.Passed && err != nil {
		t.Errorf("the report says the scenario passed but the command exited non-zero: %v", err)
	}
	if !r.Passed && err == nil {
		t.Error("the report says the scenario failed but the command exited zero; a CI step " +
			"would not notice")
	}
	return r
}

// assertFailedAsDeclared checks a control scenario's report assertion by
// assertion. It works from the individual results rather than from the report's
// own failed_as_declared, so the command cannot vouch for itself.
func assertFailedAsDeclared(t *testing.T, scenario *fault.Scenario, r report) {
	t.Helper()
	if r.Passed {
		t.Errorf("scenario %s exists to fail %v and was reported as passing",
			scenario.Name, scenario.ExpectFailures)
	}
	if !r.FailedAsDeclared {
		t.Errorf("scenario %s was not reported as failing the way it declares", scenario.Name)
	}
	seen := map[string]bool{}
	for _, res := range r.Results {
		seen[res.Name] = true
		if mustFail := slices.Contains(scenario.ExpectFailures, res.Name); mustFail == res.Passed {
			t.Errorf("%s: passed=%v (expected %s, got %s), but the scenario declares that only %v must fail",
				res.Name, res.Passed, res.Expected, res.Actual, scenario.ExpectFailures)
		}
	}
	for _, name := range scenario.ExpectFailures {
		if !seen[name] {
			t.Errorf("%s was declared to fail and was never evaluated", name)
		}
	}
}

type testWriter struct{ t *testing.T }

func (w *testWriter) Write(p []byte) (int, error) {
	for _, line := range strings.Split(strings.TrimRight(string(p), "\n"), "\n") {
		if line != "" {
			w.t.Logf("  %s", line)
		}
	}
	return len(p), nil
}

// TestShippedCrashScenariosFailWithoutTheirCrash evaluates each shipped crash
// scenario against a clean run of its workflow. Before required faults existed
// both passed: every other assertion holds perfectly well when nothing went
// wrong.
func TestShippedCrashScenariosFailWithoutTheirCrash(t *testing.T) {
	root := testsupport.ModuleRoot(t)
	clean := &replay.RunState{RunID: uuid.New(), Status: replay.StatusSucceeded}
	checked := 0
	files, err := filepath.Glob(filepath.Join(root, "examples", "scenarios", "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		scenario, err := fault.LoadScenario(file)
		if err != nil {
			t.Fatal(err)
		}
		if !scenario.NeedsSeparateWorkers() {
			continue
		}
		checked++
		report := assert.Evaluate(scenario, clean, nil, effect.Summary{Executions: 1})
		if report.Passed || !slices.ContainsFunc(report.Failures(), func(r assert.Result) bool {
			return r.Name == "required_faults"
		}) {
			t.Errorf("%s passes on a run in which no worker was killed", scenario.Name)
		}
	}
	if checked < 2 {
		t.Fatalf("found %d crash scenarios, want at least 2", checked)
	}
}
