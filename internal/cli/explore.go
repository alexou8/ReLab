package cli

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/alexou8/relab/internal/config"
	"github.com/alexou8/relab/internal/engine"
	"github.com/alexou8/relab/internal/explore"
	"github.com/alexou8/relab/internal/fault"
	"github.com/alexou8/relab/internal/lab"
)

// ExitError carries the status a command wants the process to exit with. Its
// message has already reached the user.
type ExitError struct{ Code int }

func (e ExitError) Error() string { return fmt.Sprintf("exit status %d", e.Code) }

// recordedExploration is what --json prints: the report, and what made it.
type recordedExploration struct {
	Provenance
	*explore.Report
}

func newExploreCmd(g *global, version string) *cobra.Command {
	var (
		opts        explore.Options
		seed        int64
		workers     int
		timeout     time.Duration
		outDir      string
		strict      bool
		minimize    string
		workflowRef string
	)
	cmd := &cobra.Command{
		Use:   "explore <workflow-file|workflow-name>",
		Short: "Crash a workflow at every point a clean run passes through, and in pairs",
		Long: "Runs the workflow once with nothing injected and reads from that run which tasks,\n" +
			"attempts and effects it had. Then, for each attempt, it runs the workflow again and\n" +
			"kills the worker after the claim, after the start, after each effect but before its\n" +
			"record, and after the work but before the acknowledgement, and once more delivers the\n" +
			"task twice. What survives is tried in pairs until --max-runs is used up. Every run\n" +
			"is a new one with its own worker processes, and the kills are real.\n\n" +
			"Each run must complete, lose no task, repeat no effect, and leave a journal that\n" +
			"audits. A failure is repeated, reduced until no fault in it can be left out, and\n" +
			"written as a scenario `relab test` runs.\n\n" +
			"An effect repeated because the worker died before anything recorded it is reported\n" +
			"as a hazard and not a failure, if it went through TaskContext.Do: no ledger can\n" +
			"prevent it, and an idempotency key on the other side can. See docs/explore.md.\n\n" +
			"A clean result is evidence about the runs that were made and not proof. The report\n" +
			"lists what was not looked at.\n\n" +
			"Exits 0 if nothing unexpected broke, 1 if something did, and 2 if the exploration\n" +
			"could not be completed.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if opts.MaxRuns < 1 || opts.Parallel < 1 || opts.Confirm < 1 || workers < 1 {
				return fmt.Errorf("--max-runs, --parallel, --confirm and --workers must be at least 1")
			}
			if !g.json {
				opts.Progress = func(message string) { cmd.PrintErrln("explore: " + message) }
			}
			runner, closeDB, err := g.newExploreRunner(ctx, args[0])
			if err != nil {
				return incomplete(cmd, err)
			}
			defer closeDB()
			runner.Seed, runner.Workers, runner.Timeout = seed, workers, timeout
			opts.MaxAttempts = func(task string) int { return runner.Definition.RetryFor(task).MaxAttempts }

			if looksLikePath(args[0]) {
				workflowRef = filepath.ToSlash(args[0])
			}
			target := explore.Target{
				Dir: outDir, Workflow: workflowRef, Seed: seed,
				Command: func(path string) string { return reproduction(args[0], path, workers, timeout) },
			}
			if minimize != "" {
				return runMinimize(cmd, g, runner, minimize, target, opts)
			}

			result, err := explore.Explore(ctx, runner, opts)
			if errors.Is(err, explore.ErrBaseline) {
				cmd.PrintErrf("relab: %v (run %s)\nThere is nothing to explore until that is fixed.\n",
					err, result.Baseline.RunID)
				return ExitError{explore.ExitBroken}
			}
			if err != nil {
				return incomplete(cmd, err)
			}
			for i := range result.Failures {
				// Not being able to keep a failure does not undo having found it.
				if err := target.Write(runner.Definition.Name, &result.Failures[i]); err != nil {
					cmd.PrintErrln("relab:", err)
				}
			}
			report := explore.NewReport(runner.Definition.Name, runner.Definition.Version, seed, result)
			report.HazardsFail, report.Inspect = strict, "relab run inspect"
			if g.json {
				if err := writeJSON(cmd, recordedExploration{provenance(version), report}); err != nil {
					return err
				}
			} else {
				cmd.Print("\n" + report.Human())
			}
			return exitWith(report.ExitCode())
		},
	}
	f := cmd.Flags()
	f.IntVar(&opts.MaxRuns, "max-runs", explore.DefaultMaxRuns, "how many crash points and pairs to try; repeating a failure is not counted")
	f.IntVar(&opts.Parallel, "parallel", explore.DefaultParallel, "runs in flight at once")
	f.IntVar(&workers, "workers", explore.DefaultWorkers, "worker processes per run")
	f.IntVar(&opts.Confirm, "confirm", explore.DefaultConfirm, "how many times to repeat a failure before believing it")
	f.BoolVar(&opts.SkipPairs, "no-pairs", false, "try single crash points only")
	f.Int64Var(&seed, "seed", explore.DefaultSeed, "seed for every run")
	f.DurationVar(&timeout, "timeout", explore.DefaultTimeout, "a run that takes longer than this did not complete")
	f.StringVar(&outDir, "out", explore.DefaultOut, "directory for the scenario files of what broke")
	f.BoolVar(&strict, "strict", false, "exit 1 on hazards too")
	f.StringVar(&minimize, "minimize", "",
		"instead of exploring, reduce this failing scenario until no fault in it can be left out")
	return cmd
}

// newExploreRunner opens the database and prepares the workflow. The caller must
// call closeDB.
func (g *global) newExploreRunner(ctx context.Context, workflowArg string) (_ *explore.LabRunner, closeDB func(), err error) {
	db, err := g.openDB(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if err != nil {
			db.Close()
		}
	}()
	if _, err := db.Migrate(ctx); err != nil {
		return nil, nil, err
	}
	timing, err := lab.Timing()
	if err != nil {
		return nil, nil, err
	}
	eng, err := engine.New(db, engine.Options{Timing: timing, Logger: newLogger()})
	if err != nil {
		return nil, nil, err
	}
	wf, def, err := resolveWorkflow(ctx, eng, workflowArg)
	if err != nil {
		return nil, nil, err
	}
	l, err := g.newLab(eng)
	if err != nil {
		return nil, nil, err
	}
	// Dozens of runs whose workers all narrate their own deaths would bury the
	// result. What a worker said is still quoted when it could not run.
	l.WorkerOutput, l.Logger = nil, nil
	start := l.Worker
	l.Worker = func(runID uuid.UUID, scenarioPath string) *exec.Cmd {
		cmd := start(runID, scenarioPath)
		cmd.Env = append(cmd.Env, config.EnvLogLevel+"=error")
		return cmd
	}
	return &explore.LabRunner{Lab: l, Workflow: wf, Definition: def}, db.Close, nil
}

func runMinimize(cmd *cobra.Command, g *global, runner explore.Runner, path string,
	target explore.Target, opts explore.Options) error {
	scenario, err := fault.LoadScenario(path)
	if err != nil {
		return incomplete(cmd, err)
	}
	failure, runs, err := explore.Minimize(cmd.Context(), runner, scenario.Faults, opts)
	if errors.Is(err, explore.ErrBaseline) {
		cmd.PrintErrf("relab: %v\n", err)
		return ExitError{explore.ExitBroken}
	}
	if err != nil {
		return incomplete(cmd, err)
	}
	if failure == nil {
		if g.json {
			return writeJSON(cmd, map[string]any{"runs": runs, "failure": nil})
		}
		cmd.Printf("%s breaks none of the invariants explore checks, so there is nothing to reduce (%d runs)\n",
			path, runs)
		return nil
	}
	if err := target.Write(scenario.Name+"-minimized", failure); err != nil {
		cmd.PrintErrln("relab:", err)
	}
	if g.json {
		if err := writeJSON(cmd, map[string]any{"runs": runs, "failure": failure}); err != nil {
			return err
		}
	} else {
		cmd.Printf("%d faults reduced to %d in %d runs, reproduced in %d of %d repeats\n",
			len(scenario.Faults), len(failure.Faults), runs, failure.Reproduced, failure.Repeats)
		for _, one := range failure.Faults {
			cmd.Printf("  %s\n", one)
		}
		if failure.Verdict == explore.Hazard {
			cmd.Printf("  a hazard: the known window between an effect and its record, which only the receiver can close\n")
		}
		if failure.Missed != "" {
			cmd.Printf("  not all of these took part: %s\n", failure.Missed)
		}
		if failure.Scenario != "" {
			cmd.Printf("  written to %s\n  %s\n", failure.Scenario, failure.Command)
		}
	}
	return ExitError{explore.ExitBroken}
}

// incomplete reports an error that says nothing about the workflow.
func incomplete(cmd *cobra.Command, err error) error {
	cmd.PrintErrln("relab:", err)
	return ExitError{explore.ExitIncomplete}
}

func exitWith(code int) error {
	if code == 0 {
		return nil
	}
	return ExitError{code}
}

// reproduction is the command that runs a failure again, with the workers and
// the time it was found under. A run that broke for want of either does not
// break without.
func reproduction(workflow, scenarioPath string, workers int, timeout time.Duration) string {
	return fmt.Sprintf("relab test %s --scenario %s --workers %d --timeout %s",
		workflow, filepath.ToSlash(scenarioPath), workers, timeout)
}
