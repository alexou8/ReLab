package cli

import (
	"embed"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/alexou8/relab/internal/assert"
	"github.com/alexou8/relab/internal/config"
	"github.com/alexou8/relab/internal/engine"
	"github.com/alexou8/relab/internal/event"
	"github.com/alexou8/relab/internal/fault"
	"github.com/alexou8/relab/internal/lab"
	"github.com/alexou8/relab/internal/proc"
	"github.com/alexou8/relab/internal/sink"
)

// The demo's workflows and scenarios travel inside the binary.
//
// A first run should need a database and nothing else — no checkout, no
// examples directory, no remembering which scenario tells the
// story. They are the same files the corpus runs, copied at build time rather
// than rewritten, so the demo cannot drift into being a nicer story than the
// tests actually prove.
//
//go:embed demoassets/*.yaml
var demoAssets embed.FS

// demoTiming compresses the production defaults so a reviewer watches a
// recovery rather than waiting for one. The relationships are what matter and
// are preserved: renewal at a third of the lease, LOST at five beats.
var demoTiming = map[string]string{
	// The demo's output is the story, not the logs. An operator debugging one
	// sets RELAB_LOG_LEVEL themselves and this leaves it alone.
	config.EnvLogLevel:           "warn",
	config.EnvLeaseDuration:      "2s",
	config.EnvLeaseRenewInterval: "700ms",
	config.EnvHeartbeatInterval:  "400ms",
	config.EnvReaperInterval:     "200ms",
}

// demoCase is one half of the experiment.
type demoCase struct {
	name     string
	workflow string
	scenario string
	charges  string
	// wantCharges is what the payment stand-in must have counted for the demo to
	// have shown what it claims to show.
	wantCharges int
}

// The two halves differ in how `charge` calls the payment stand-in, and in
// nothing else. TestTheExperimentChangesOneThing holds the files to that.
var demoCases = []demoCase{
	{
		name: "protected", workflow: "effectful.yaml",
		scenario: "worker-crash-effectful.yaml", charges: "TaskContext.Do", wantCharges: 1,
	},
	{
		name: "unprotected", workflow: "effectful-unprotected.yaml",
		scenario: "worker-crash-unprotected.yaml", charges: "a direct call", wantCharges: 2,
	},
}

// demoOutcome is what one half produced.
type demoOutcome struct {
	RunID   uuid.UUID      `json:"run_id"`
	Events  int            `json:"events"`
	Charges int            `json:"charges"`
	Report  *assert.Report `json:"report"`
}

// check reports an outcome that does not support the story being told. The demo
// is the project's argument, so it is not allowed to print one the run did not
// make.
func (o demoOutcome) check(c demoCase) error {
	if o.Charges != c.wantCharges {
		return fmt.Errorf("the %s run was charged %d times, expected %d (run %s)",
			c.name, o.Charges, c.wantCharges, o.RunID)
	}
	if !o.Report.Passed && !o.Report.FailedAsDeclared {
		return fmt.Errorf("the %s run did not end the way its scenario declares:\n%s",
			c.name, o.Report.Human())
	}
	return nil
}

func newDemoCmd(g *global) *cobra.Command {
	var (
		keep    bool
		timeout time.Duration
	)
	cmd := &cobra.Command{
		Use:   "demo",
		Short: "Same crash, two outcomes: kill a worker after it charges, with and without protection",
		Long: "Runs one three-step workflow twice against two real worker processes, and both\n" +
			"times kills the worker holding the charge step after the charge has been made and\n" +
			"before it could acknowledge it. The first run charges through TaskContext.Do and\n" +
			"ends with one charge. The second calls the provider directly and ends with two,\n" +
			"which ReLab's duplicate_effects assertion catches.\n\n" +
			"The payment provider is a stand-in: a table that counts every charge it is sent,\n" +
			"independently of the ledger. No money is involved.\n\n" +
			"Everything it needs is inside the binary; it needs a PostgreSQL and nothing else.\n" +
			"The workflows and scenarios are the same files the test corpus runs. It exits\n" +
			"non-zero if either run does not end as described.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()

			dir, cleanup, err := unpackDemo(keep)
			if err != nil {
				return err
			}
			defer cleanup()

			// The compressed timings are set for this process and inherited by
			// the workers it spawns, so the demo does not depend on what the
			// caller happens to have exported.
			for name, value := range demoTiming {
				if _, ok := os.LookupEnv(name); ok {
					continue
				}
				if err := os.Setenv(name, value); err != nil {
					return fmt.Errorf("set %s for the demo: %w", name, err)
				}
			}

			db, err := g.openDB(ctx)
			if err != nil {
				return err
			}
			defer db.Close()
			if _, err := db.Migrate(ctx); err != nil {
				return err
			}
			timing, err := config.TimingFromEnv()
			if err != nil {
				return err
			}
			eng, err := engine.New(db, engine.Options{Timing: timing, Logger: newLogger()})
			if err != nil {
				return err
			}

			if !g.json {
				cmd.Printf("One workflow (import, charge, report), run twice on two worker processes.\n"+
					"Each time, the worker holding `charge` is ended with %s after the charge\n"+
					"and before the acknowledgement.\n", proc.KillMethod)
			}
			// What makes the two runs one experiment, for a reader who finds them
			// among others: whoever compares them must not pair halves of two.
			invocation := "demo-" + uuid.NewString()
			outcomes := make(map[string]demoOutcome, len(demoCases))
			for i, c := range demoCases {
				if !g.json {
					cmd.Printf("\n[%d/%d] %s: charging through %s\n\n", i+1, len(demoCases), c.name, c.charges)
				}
				outcome, err := runDemoCase(cmd, g, eng, dir, c, invocation, timeout)
				if err != nil {
					return err
				}
				if err := outcome.check(c); err != nil {
					return err
				}
				outcomes[c.name] = outcome
			}

			if g.json {
				return writeJSON(cmd, outcomes)
			}
			compare(cmd, outcomes)
			return nil
		},
	}
	cmd.Flags().BoolVar(&keep, "keep-files", false,
		"leave the unpacked workflows and scenarios on disk, and print where")
	cmd.Flags().DurationVar(&timeout, "timeout", 2*time.Minute, "give up on each run after this long")
	return cmd
}

// runDemoCase runs one half of the experiment and reads back what happened. The
// halves run one after the other so that each can be narrated as it ends.
func runDemoCase(cmd *cobra.Command, g *global, eng *engine.Engine, dir string,
	c demoCase, invocation string, timeout time.Duration) (demoOutcome, error) {
	ctx := cmd.Context()
	scenario, err := fault.LoadScenario(filepath.Join(dir, c.scenario))
	if err != nil {
		return demoOutcome{}, err
	}
	def, err := parseFile(filepath.Join(dir, c.workflow), true)
	if err != nil {
		return demoOutcome{}, err
	}
	wf, err := eng.RegisterWorkflow(ctx, def)
	if err != nil {
		return demoOutcome{}, err
	}
	runner, err := g.newLab(eng)
	if err != nil {
		return demoOutcome{}, err
	}
	outcome, err := runner.Run(ctx, lab.Experiment{
		Workflow: wf, Definition: def, Scenario: scenario, Workers: 2, Timeout: timeout,
		CorrelationID: invocation,
	})
	if err != nil {
		return demoOutcome{}, err
	}
	runID := outcome.RunID
	if outcome.TimedOut {
		return demoOutcome{}, fmt.Errorf("run %s did not finish within %s", runID, timeout)
	}
	events, err := eng.Events(ctx, runID)
	if err != nil {
		return demoOutcome{}, err
	}
	charges, err := sink.New(eng.DB()).ForRun(ctx, runID, maxDemoCharges)
	if err != nil {
		return demoOutcome{}, err
	}
	if !g.json {
		narrate(cmd, events, charges)
	}
	return demoOutcome{RunID: runID, Events: len(events), Charges: len(charges), Report: outcome.Report}, nil
}

// maxDemoCharges bounds the read of the stand-in's records. The charge step has
// three attempts, so anything near this is already a failure.
const maxDemoCharges = 100

// narrate prints the milestones of the run in plain language beside the event
// type that records each one, with the provider's own record of each charge in
// its place between them. The type is never dropped: it is what someone checks
// the sentence against.
func narrate(cmd *cobra.Command, events []event.Event, charges []sink.Charge) {
	meaning := map[event.Type]string{
		event.FaultInjected:     "the worker holding `charge` was killed before it could acknowledge",
		event.WorkerLost:        "its heartbeats stopped, so it was declared gone",
		event.TaskLeaseExpired:  "nobody renewed its hold on the task",
		event.TaskRequeued:      "the task became claimable again",
		event.SideEffectSkipped: "the retry asked to charge; the ledger had that key, so it did not",
		event.RunSucceeded:      "every task finished",
	}
	if len(events) == 0 {
		return
	}
	start := events[0].OccurredAt
	line := func(ref, what, text string, at time.Time) {
		cmd.Printf("  %-5s %6.2fs  %-20s %s\n", ref, at.Sub(start).Seconds(), what, text)
	}
	charged := 0
	chargesUntil := func(at time.Time) {
		for charged < len(charges) && !charges[charged].ChargedAt.After(at) {
			c := charges[charged]
			charged++
			line("sink", "charge "+strconv.Itoa(charged),
				fmt.Sprintf("the payment stand-in accepted a charge from attempt %d", c.Attempt), c.ChargedAt)
		}
	}
	for _, e := range events {
		chargesUntil(e.OccurredAt)
		text, ok := meaning[e.Type]
		if e.Type == event.TaskLeased && e.TaskName == "charge" {
			// A claim before the kill and one after it are the same event type
			// and a different sentence.
			text, ok = "a worker claimed `charge`", true
			var p event.TaskLeasedPayload
			if err := event.Decode(e.Payload, &p); err == nil && p.Attempt > 1 {
				text = fmt.Sprintf("a worker claimed `charge` again, as attempt %d", p.Attempt)
			}
		}
		if ok {
			line(fmt.Sprintf("#%d", e.Seq), string(e.Type), text, e.OccurredAt)
		}
	}
}

// compare prints the two outcomes side by side.
func compare(cmd *cobra.Command, outcomes map[string]demoOutcome) {
	row := func(label string, value func(demoOutcome) string) {
		cmd.Printf("  %-34s", label)
		for _, c := range demoCases {
			cmd.Printf(" %-16s", value(outcomes[c.name]))
		}
		cmd.Println()
	}
	cmd.Printf("\n  %-34s %-16s %-16s\n", "Same crash, two outcomes", "protected", "unprotected")
	row("workflow finished", func(o demoOutcome) string { return o.Report.FinalState })
	row("tasks lost", func(o demoOutcome) string { return strconv.Itoa(o.Report.LostTasks) })
	row("charges the payment stand-in saw", func(o demoOutcome) string { return strconv.Itoa(o.Charges) })
	row("ReLab: duplicate_effects = 0", func(o demoOutcome) string {
		for _, r := range o.Report.Results {
			if r.Name != "duplicate_effects" {
				continue
			}
			if r.Passed {
				return fmt.Sprintf("PASS (found %s)", r.Actual)
			}
			return fmt.Sprintf("FAIL (found %s)", r.Actual)
		}
		return "not asserted"
	})
	cmd.Printf("\nBoth workflows report success. Only counting the charges tells them apart.\n")
	for _, c := range demoCases {
		cmd.Printf("  relab run inspect %s   # %s\n", outcomes[c.name].RunID, c.name)
	}
	cmd.Printf("What is and is not guaranteed: docs/reliability.md\n")
}

// unpackDemo writes the embedded files somewhere the spawned workers can read
// them, because a worker is a separate process and cannot see this binary's
// embedded filesystem.
func unpackDemo(keep bool) (string, func(), error) {
	dir, err := os.MkdirTemp("", "relab-demo-")
	if err != nil {
		return "", nil, fmt.Errorf("make a directory for the demo files: %w", err)
	}
	entries, err := demoAssets.ReadDir("demoassets")
	if err != nil {
		return "", nil, fmt.Errorf("read the embedded demo files: %w", err)
	}
	for _, entry := range entries {
		data, err := demoAssets.ReadFile(path.Join("demoassets", entry.Name()))
		if err != nil {
			return "", nil, fmt.Errorf("read embedded %s: %w", entry.Name(), err)
		}
		if err := os.WriteFile(filepath.Join(dir, entry.Name()), data, 0o600); err != nil {
			return "", nil, fmt.Errorf("write %s: %w", entry.Name(), err)
		}
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	if keep {
		cleanup = func() { fmt.Printf("\nDemo files left in %s\n", dir) }
	}
	return dir, cleanup, nil
}
