package explore

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/alexou8/relab/internal/fault"
)

// Report is an exploration as it is shown to people and to CI.
type Report struct {
	Workflow string `json:"workflow"`
	Version  int    `json:"version"`
	// Seed is what every run used. The same seed repeats the retry delays, not
	// the interleaving of the workers.
	Seed int64 `json:"seed"`
	*Result
	// Complete reports that every single crash point was tried and learned from.
	Complete bool `json:"complete"`
	// Counts is how many points and pairs came to each verdict.
	Counts     map[string]map[Verdict]int `json:"counts"`
	DurationMS int64                      `json:"duration_ms"`
	// NotCovered is what no exploration of this kind looks at. It is part of
	// the result so that a green one cannot be quoted without it.
	NotCovered []string `json:"not_covered"`
	// HazardsFail reports that hazards were asked to be treated as failures.
	HazardsFail bool `json:"hazards_fail,omitempty"`
	// Inspect is the command that shows a run, given its id. It is empty where
	// the runs do not outlive the exploration.
	Inspect string `json:"-"`
}

// notCovered is stated on every report.
var notCovered = []string{
	"crashes at any other instant, such as halfway through an effect or between two effects",
	"effects performed outside TaskContext.Do and DoUnprotected, which ReLab never sees",
	"failures of PostgreSQL, the network or the coordinator",
	"three or more faults together",
	"other inputs, other interleavings of the workers, and handler paths the clean run did not take",
}

// NewReport summarises a result.
func NewReport(workflow string, version int, seed int64, result *Result) *Report {
	r := &Report{
		Workflow: workflow, Version: version, Seed: seed, Result: result,
		DurationMS: result.Duration.Milliseconds(), NotCovered: notCovered,
		Counts: map[string]map[Verdict]int{"points": count(result.Points), "pairs": count(result.Pairs)},
	}
	c := r.Counts["points"]
	r.Complete = len(result.Points) > 0 && c[NotRun]+c[NotReached]+c[Errored] == 0
	return r
}

func count(findings []Finding) map[Verdict]int {
	out := map[Verdict]int{}
	for _, f := range findings {
		out[f.Verdict]++
	}
	return out
}

// Exit codes. They separate "your workflow broke" from "this did not get done",
// because a CI job has to treat the two differently.
const (
	ExitClean      = 0
	ExitBroken     = 1
	ExitIncomplete = 2
)

// ExitCode is what a CI step should exit with. An unstable failure counts as
// broken: something that breaks once in three runs breaks.
func (r *Report) ExitCode() int {
	hazards := r.Counts["points"][Hazard] + r.Counts["pairs"][Hazard]
	switch {
	case len(r.Failures) > 0, r.HazardsFail && hazards > 0:
		return ExitBroken
	case !r.Complete, r.Counts["pairs"][Errored] > 0:
		return ExitIncomplete
	default:
		return ExitClean
	}
}

// Human renders the report for a terminal.
func (r *Report) Human() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s v%d, seed %d: %d runs in %s\n\n", r.Workflow, r.Version, r.Seed,
		r.Runs, r.Duration.Round(100*time.Millisecond))
	r.matrix(&b)
	r.pairs(&b)
	r.hazards(&b)
	r.failures(&b)
	r.unlearned(&b)

	b.WriteString("\nNot looked at:\n")
	if n := r.PairsPossible - len(r.Pairs) + r.Counts["pairs"][NotRun]; n > 0 {
		fmt.Fprintf(&b, "  - %d of the %d pairs, for want of runs (--max-runs)\n", n, r.PairsPossible)
	}
	for _, line := range r.NotCovered {
		fmt.Fprintf(&b, "  - %s\n", line)
	}
	b.WriteString("\n" + r.conclusion() + "\n")
	return b.String()
}

func (r *Report) conclusion() string {
	switch r.ExitCode() {
	case ExitBroken:
		if len(r.Failures) == 0 {
			return "HAZARDS: nothing else broke, and hazards were asked to fail this run."
		}
		return fmt.Sprintf("BROKEN: %d of the combinations tried broke the workflow.", len(r.Failures))
	case ExitIncomplete:
		return "INCOMPLETE: nothing broke in the runs that were made, and some crash points were not learned from."
	default:
		return "Nothing unexpected broke in the runs above. That is evidence about those runs, not proof of correctness."
	}
}

var headings = map[Kind]string{
	AfterClaim: "after claim", AfterStart: "after start", BeforeRecord: "effect, no record",
	BeforeAck: "done, no ack", Duplicate: "delivered twice",
}

// severity orders verdicts for a cell that stands for several effects.
var severity = []Verdict{Passed, NotRun, NotReached, Errored, Hazard, Unstable, Failed}

// matrix prints one row per task and attempt and one column per kind.
func (r *Report) matrix(b *strings.Builder) {
	type row struct {
		task    string
		attempt int
	}
	var rows []row
	cells := map[row]map[Kind]Verdict{}
	width := len("task")
	retried := false
	for _, f := range r.Points {
		p := f.Points[0]
		k := row{p.Task, p.Attempt}
		if cells[k] == nil {
			cells[k] = map[Kind]Verdict{}
			rows = append(rows, k)
			width = max(width, len(p.Task))
			retried = retried || p.Attempt > 1
		}
		if worst, ok := cells[k][p.Kind]; !ok ||
			slices.Index(severity, f.Verdict) > slices.Index(severity, worst) {
			cells[k][p.Kind] = f.Verdict
		}
	}
	name := func(k row) string {
		if retried {
			return fmt.Sprintf("%s #%d", k.task, k.attempt)
		}
		return k.task
	}
	if retried {
		width += len(" #10")
	}
	line := func(first string, cell func(Kind) string) {
		text := fmt.Sprintf("  %-*s", width, first)
		for _, kind := range Kinds {
			text += fmt.Sprintf("  %-*s", len(headings[kind]), cell(kind))
		}
		b.WriteString(strings.TrimRight(text, " ") + "\n")
	}
	line("task", func(k Kind) string { return headings[k] })
	for _, k := range rows {
		line(name(k), func(kind Kind) string {
			if v, ok := cells[k][kind]; ok {
				return string(v)
			}
			return "-"
		})
	}
}

func (r *Report) pairs(b *strings.Builder) {
	if r.PairsPossible == 0 {
		return
	}
	c := r.Counts["pairs"]
	fmt.Fprintf(b, "\n  pairs: %d of %d tried", len(r.Pairs)-c[NotRun], r.PairsPossible)
	for _, v := range severity {
		if c[v] > 0 && v != NotRun {
			fmt.Fprintf(b, ", %d %s", c[v], v)
		}
	}
	b.WriteString("\n")
}

func (r *Report) hazards(b *strings.Builder) {
	var lines []string
	for _, f := range slices.Concat(r.Points, r.Pairs) {
		if f.Verdict == Hazard {
			lines = append(lines, fmt.Sprintf("  %s\n    %s\n    run %s\n",
				describe(f.Points), f.Trials[0].Violations[0], f.Trials[0].RunID))
		}
	}
	if len(lines) == 0 {
		return
	}
	b.WriteString("\nHazards, expected of at-least-once delivery:\n" + strings.Join(lines, ""))
	b.WriteString("  The effect happened and the worker died before anything recorded it, so the\n" +
		"  retry repeated it. Send the downstream the effect's idempotency key, and return\n" +
		"  sdk.Deduplicated when it recognises one.\n")
}

func (r *Report) failures(b *strings.Builder) {
	if len(r.Failures) == 0 {
		return
	}
	b.WriteString("\nBroken:\n")
	for _, f := range r.Failures {
		faults := make([]string, 0, len(f.Faults))
		for _, one := range f.Faults {
			faults = append(faults, one.String())
		}
		fmt.Fprintf(b, "  %s\n", strings.Join(faults, ", then "))
		for _, v := range f.Violations {
			fmt.Fprintf(b, "    %s\n", v)
		}
		if f.Missed != "" {
			fmt.Fprintf(b, "    not all of these took part: %s\n", f.Missed)
		}
		switch {
		case f.Repeats == 0:
			b.WriteString("    it could not be repeated, so this is one run's word\n")
		case f.Verdict == Unstable:
			fmt.Fprintf(b, "    UNSTABLE: it broke the same way in %d of %d repeats\n", f.Reproduced, f.Repeats)
		default:
			fmt.Fprintf(b, "    broke the same way in all %d repeats\n", f.Repeats)
		}
		if r.Inspect != "" {
			fmt.Fprintf(b, "    timeline:  %s %s\n", r.Inspect, f.RunID)
		}
		if f.Command != "" {
			fmt.Fprintf(b, "    reproduce: %s\n", f.Command)
		}
	}
}

// unlearned lists the single points that were not tried or taught nothing.
func (r *Report) unlearned(b *strings.Builder) {
	var lines []string
	for _, f := range r.Points {
		switch f.Verdict {
		case NotRun:
			lines = append(lines, fmt.Sprintf("  %s: not run\n", describe(f.Points)))
		case NotReached:
			lines = append(lines, fmt.Sprintf("  %s: %s\n", describe(f.Points), f.Trials[0].Missed))
		case Errored:
			lines = append(lines, fmt.Sprintf("  %s: %s\n", describe(f.Points), f.Error))
		}
	}
	if len(lines) > 0 {
		b.WriteString("\nCrash points nothing was learned from:\n" + strings.Join(lines, ""))
	}
}

func describe(points []Point) string {
	names := make([]string, 0, len(points))
	for _, p := range points {
		names = append(names, p.String())
	}
	return strings.Join(names, ", then ")
}

// Target says where and how failures are written down.
type Target struct {
	// Dir receives one scenario file per failure. It is created when needed.
	Dir string
	// Workflow is recorded in the file, so it can be run without being told
	// which definition it belongs to.
	Workflow string
	Seed     int64
	// Command returns how to run a written file.
	Command func(path string) string
}

// maxName keeps file names well inside what file systems and terminals take.
const maxName = 100

var unsafeName = regexp.MustCompile(`[^a-z0-9-]+`)

// Write puts a failure into a scenario file and records where. The file is an
// ordinary scenario: it fails while the bug is there and passes once it is
// fixed, so it can be kept as a regression test.
//
// A file that is already there is never written to. If it holds the same
// scenario it is the one to use, whatever notes have been added to it; if it no
// longer does, that is an error.
func (t Target) Write(workflow string, f *Failure) error {
	parts := []string{workflow}
	for _, one := range f.Faults {
		parts = append(parts, one.Target.Task, string(one.Type), "at", string(one.At))
		if one.Target.Effect != "" {
			parts = append(parts, one.Target.Effect)
		}
		if one.Target.Attempt > 1 {
			parts = append(parts, fmt.Sprintf("attempt-%d", one.Target.Attempt))
		}
	}
	name := unsafeName.ReplaceAllString(strings.ToLower(strings.Join(parts, "-")), "-")
	name = strings.Trim(name[:min(len(name), maxName)], "-")

	scenario, err := scenarioFor(name, t.Seed, f.Faults)
	if err != nil {
		return err
	}
	scenario.Workflow = t.Workflow
	if scenario, err = fault.Build(*scenario); err != nil {
		return err
	}
	// What was cut off or replaced above may be all that tells two failures
	// apart, so the name ends in a digest of the scenario itself.
	scenario.Name = name + "-" + scenario.Hash[:8]
	if scenario, err = fault.Build(*scenario); err != nil {
		return err
	}
	raw, err := scenario.YAML()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(t.Dir, 0o750); err != nil {
		return fmt.Errorf("explore: make a directory for failures: %w", err)
	}
	path := filepath.Join(t.Dir, scenario.Name+".yaml")
	var command string
	if t.Command != nil {
		command = t.Command(path)
	}

	var b strings.Builder
	b.WriteString("# Found by relab explore. With these faults the workflow broke:\n")
	for _, v := range f.Violations {
		fmt.Fprintf(&b, "#   %s\n", strings.ReplaceAll(v.String(), "\n", " "))
	}
	switch {
	case f.Repeats == 0:
		b.WriteString("# It could not be repeated.\n")
	case f.Verdict == Unstable:
		fmt.Fprintf(&b, "# It did not always: %d of %d repeats broke the same way.\n", f.Reproduced, f.Repeats)
	default:
		fmt.Fprintf(&b, "# It broke the same way in all %d repeats.\n", f.Repeats)
	}
	b.WriteString("# It fails until that is fixed, and is a regression test after.\n")
	if command != "" {
		fmt.Fprintf(&b, "#   %s\n", command)
	}
	content := b.String() + string(raw)
	if err := createScenario(path, []byte(content), scenario.Hash); err != nil {
		return err
	}
	f.Scenario, f.Command, f.ScenarioYAML = path, command, content
	return nil
}

// createScenario writes a new file, or accepts one that is there with the same
// scenario in it. Creating it exclusively is what decides which of the two this
// is, so that nothing saved in between is lost.
func createScenario(path string, content []byte, hash string) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // named by the caller's --out
	if errors.Is(err, fs.ErrExist) {
		existing, err := fault.LoadScenario(path)
		if err != nil {
			return fmt.Errorf("explore: %s is in the way of a failure's scenario: %w", path, err)
		}
		if existing.Hash != hash {
			return fmt.Errorf("explore: %s has been edited since it was written, "+
				"so this failure was not written over it", path)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("explore: write a failure: %w", err)
	}
	_, err = file.Write(content)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		// Half a scenario would be in the way of the next one.
		_ = os.Remove(path)
		return fmt.Errorf("explore: write a failure: %w", err)
	}
	return nil
}

// scenarioFor is the scenario every trial runs under: some faults, and the
// invariants every run is held to.
func scenarioFor(name string, seed int64, faults []fault.Fault) (*fault.Scenario, error) {
	zero := 0
	return fault.Build(fault.Scenario{
		Name: name, Seed: seed, Faults: faults,
		Assert: fault.Assertions{RunStatus: "SUCCEEDED", LostTasks: &zero, DuplicateEffects: &zero},
	})
}
