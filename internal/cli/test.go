package cli

import (
	"fmt"
	"os"
	"os/exec"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/alexou8/relab/internal/config"
	"github.com/alexou8/relab/internal/engine"
	"github.com/alexou8/relab/internal/fault"
	"github.com/alexou8/relab/internal/lab"
)

func newTestCmd(g *global) *cobra.Command {
	var (
		scenarioPath string
		seed         int64
		repeat       int
		allowRandom  bool
		workers      int
		timeout      time.Duration
	)
	cmd := &cobra.Command{
		Use:   "test <workflow-file|workflow-name> --scenario <file>",
		Short: "Run a workflow under a fault scenario and assert on the recovery",
		Long: "Runs the workflow with the scenario's faults injected, replays the resulting\n" +
			"journal, and checks the scenario's assertions against it. Exits non-zero when any\n" +
			"assertion fails, so it is usable directly as a CI step.\n\n" +
			"Assertions are answered from the event journal rather than from counters the\n" +
			"runtime kept as it went, and duplicate_effects from the row written around each\n" +
			"effect execution. An effect performed outside TaskContext.Do and DoUnprotected\n" +
			"is invisible to both.\n\n" +
			"A scenario with expect_failures still exits non-zero when it fails as declared.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if scenarioPath == "" {
				return fmt.Errorf("--scenario is required; `relab run` is the command for running " +
					"a workflow without one")
			}
			scenario, err := fault.LoadScenario(scenarioPath)
			if err != nil {
				return err
			}
			if !scenario.Deterministic() && !allowRandom {
				return fmt.Errorf(
					"scenario %q uses probability-driven faults, so it passes or fails by luck; "+
						"give each fault an explicit `at:` trigger point, or pass --allow-random "+
						"for an exploratory run",
					scenario.Name)
			}
			if repeat < 1 {
				repeat = 1
			}

			db, err := g.openDB(ctx)
			if err != nil {
				return err
			}
			defer db.Close()
			if _, err := db.Migrate(ctx); err != nil {
				return err
			}

			// The same windows explore uses, so a scenario it wrote behaves the
			// same here. No other run or worker is affected by them.
			timing, err := lab.Timing()
			if err != nil {
				return err
			}
			eng, err := engine.New(db, engine.Options{Timing: timing, Logger: newLogger()})
			if err != nil {
				return err
			}
			wf, def, err := resolveWorkflow(ctx, eng, args[0])
			if err != nil {
				return err
			}

			runner, err := g.newLab(eng)
			if err != nil {
				return err
			}
			// A scenario that kills the worker process cannot be injected in the
			// process that is also driving and asserting on the run: killing
			// the test is not a test. Those scenarios are run against spawned
			// workers, and the choice is made from the scenario rather than
			// left to the caller to remember.
			if workers <= 0 && scenario.NeedsSeparateWorkers() {
				workers = 2
			}

			failures := 0
			for i := 0; i < repeat; i++ {
				outcome, err := runner.Run(ctx, lab.Experiment{
					Workflow: wf, Definition: def, Scenario: scenario, Seed: seed,
					Workers: workers, Timeout: timeout,
				})
				if err != nil {
					return err
				}
				if outcome.TimedOut {
					return fmt.Errorf("run %s did not finish within %s", outcome.RunID, timeout)
				}
				report := outcome.Report
				if g.json {
					if err := writeJSON(cmd, report); err != nil {
						return err
					}
				} else {
					if repeat > 1 {
						cmd.Printf("run %d of %d\n", i+1, repeat)
					}
					cmd.Print(report.Human())
					if i < repeat-1 {
						cmd.Println()
					}
				}
				if !report.Passed {
					failures++
				}
			}

			if failures > 0 {
				if !g.json {
					cmd.Printf("\n%d of %d runs failed their assertions\n", failures, repeat)
				}
				// A failing assertion has to exit non-zero without anyone
				// parsing the output; that is the whole point of the command.
				return ErrAlreadyReported
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&scenarioPath, "scenario", "", "scenario file to run under (required)")
	cmd.Flags().Int64Var(&seed, "seed", 0, "override the scenario's seed")
	cmd.Flags().IntVar(&repeat, "repeat", 1, "run the scenario this many times; all must pass")
	cmd.Flags().BoolVar(&allowRandom, "allow-random", false,
		"permit probability-driven faults, which do not reproduce")
	cmd.Flags().IntVar(&workers, "workers", 0,
		"run against this many spawned worker processes instead of in this process; "+
			"implied by any scenario that kills a worker")
	cmd.Flags().DurationVar(&timeout, "timeout", 2*time.Minute, "give up on a run after this long")
	return cmd
}

// newLab returns a lab that starts its workers from this same binary.
func (g *global) newLab(eng *engine.Engine) (*lab.Lab, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("locate the relab binary to spawn workers: %w", err)
	}
	dsn, err := config.DSN(g.dsn)
	if err != nil {
		return nil, err
	}
	// The connection string goes through the environment, never the command
	// line, where every user of the machine could read it. It is set even when
	// this process was given it with --dsn, which its workers cannot see.
	env := append(os.Environ(), config.EnvDSN+"="+dsn)
	env = append(env, eng.Timing().Env()...)
	return &lab.Lab{
		Engine: eng, Registry: defaultRegistry(eng.DB()),
		WorkerOutput: os.Stderr, Logger: newLogger(),
		Worker: func(runID uuid.UUID, scenarioPath string) *exec.Cmd {
			cmd := exec.Command(self, "worker", "--concurrency", "1", //nolint:noctx // the lab stops it
				"--run", runID.String(), "--scenario", scenarioPath)
			// A copy each. Commands are built from several goroutines, and
			// adding a variable to one must not write into another's.
			cmd.Env = slices.Clone(env)
			return cmd
		},
	}, nil
}
