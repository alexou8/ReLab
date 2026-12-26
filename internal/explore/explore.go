package explore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/alexou8/relab/internal/fault"
)

// Runner performs one run of the workflow with some faults in it. Several may
// be asked for at once.
type Runner interface {
	Run(ctx context.Context, faults []fault.Fault) (*Trial, error)
}

// What an exploration does unless told otherwise. An ordinary workflow of four
// steps takes about half a minute with these.
const (
	DefaultMaxRuns  = 48
	DefaultParallel = 4
	DefaultConfirm  = 2
	DefaultWorkers  = 2
	DefaultSeed     = 1
	DefaultTimeout  = time.Minute
	// DefaultOut is where scenario files of failures go.
	DefaultOut = "relab-failures"
)

// Options configures an exploration.
type Options struct {
	// MaxRuns limits how many points and pairs are tried. Repeating and
	// reducing a failure is not counted: stopping halfway through that would
	// leave a failure nobody can reproduce.
	MaxRuns int
	// Parallel is how many runs are in flight at once.
	Parallel int
	// Confirm is how many times a failure is repeated before it is believed.
	Confirm int
	// SkipPairs stops after the single points.
	SkipPairs bool
	// MaxAttempts returns a task's retry limit.
	MaxAttempts func(task string) int
	// Progress is told what is about to happen. It may be nil.
	Progress func(message string)
}

// Finding is the outcome of one point or pair.
type Finding struct {
	Points  []Point `json:"points"`
	Verdict Verdict `json:"verdict"`
	// Trials are the runs made of it: the first, then any repeats.
	Trials []Trial `json:"trials,omitempty"`
	Error  string  `json:"error,omitempty"`
}

// Failure is a broken invariant reduced to what causes it.
type Failure struct {
	// Found is the point or pair it was first seen at.
	Found []Point `json:"found"`
	// Faults is the smallest set found that still breaks the run.
	Faults     []fault.Fault `json:"-"`
	Verdict    Verdict       `json:"verdict"`
	Violations []Violation   `json:"violations"`
	// Reproduced is how many of Repeats further runs broke the same way. A
	// repeat that could not be carried out is in neither.
	Reproduced int    `json:"reproduced"`
	Repeats    int    `json:"repeats"`
	RunID      string `json:"run_id"`
	// Missed describes the faults that never fired and are listed all the same,
	// because leaving them out was not seen to break the run in the same way.
	Missed string `json:"missed,omitempty"`
	// Scenario is the file it was written to, and Command what runs it.
	Scenario string `json:"scenario,omitempty"`
	Command  string `json:"command,omitempty"`
	// ScenarioYAML is what was written there, for a reader of the report who
	// does not have the machine it was made on.
	ScenarioYAML string `json:"scenario_yaml,omitempty"`
}

// MarshalJSON writes the faults the way the terminal does. The scenario file has
// them in the form that can be run.
func (f Failure) MarshalJSON() ([]byte, error) {
	type plain Failure
	faults := make([]string, 0, len(f.Faults))
	for _, one := range f.Faults {
		faults = append(faults, one.String())
	}
	return json.Marshal(struct {
		plain
		Faults []string `json:"faults"`
	}{plain(f), faults})
}

// Result is everything an exploration did.
type Result struct {
	Baseline Trial     `json:"baseline"`
	Points   []Finding `json:"points"`
	Pairs    []Finding `json:"pairs"`
	// PairsPossible is how many pairs there were to try; Pairs holds the ones
	// that were.
	PairsPossible int       `json:"pairs_possible"`
	Failures      []Failure `json:"failures"`
	// Runs counts every run made, including the baseline and all repeats.
	Runs     int           `json:"runs"`
	Duration time.Duration `json:"-"`
}

// ErrBaseline reports that the workflow does not complete cleanly when nothing
// is done to it, which leaves nothing to compare a crash with.
var ErrBaseline = errors.New("the workflow breaks an invariant with no fault injected")

// ErrMissed reports that a scenario broke nothing and that not all of its faults
// fired, which leaves open what would have happened if they had.
var ErrMissed = errors.New("nothing broke, but not every fault fired")

// errorLimit is how many experiments may fail to run before the rest are
// abandoned. One may be a hiccup; several are a database that has gone away.
const errorLimit = 3

type explorer struct {
	runner Runner
	opts   Options
	// slots bounds every run made, whatever it is for.
	slots chan struct{}

	mu     sync.Mutex
	runs   int
	errors int
}

func newExplorer(runner Runner, opts Options) *explorer {
	return &explorer{runner: runner, opts: opts, slots: make(chan struct{}, max(opts.Parallel, 1))}
}

// Explore tries every crash point of a workflow, then pairs of them.
//
// The error is ErrBaseline, or a baseline that could not be run. After that the
// result is always returned and says for itself what is missing from it.
func Explore(ctx context.Context, runner Runner, opts Options) (*Result, error) {
	started := time.Now()
	x := newExplorer(runner, opts)
	result := &Result{Points: []Finding{}, Pairs: []Finding{}, Failures: []Failure{}}
	defer func() { result.Runs, result.Duration = x.runs, time.Since(started) }()

	x.say("baseline: one run with nothing injected")
	baseline, err := x.run(ctx, nil)
	if err != nil {
		return result, fmt.Errorf("explore: baseline run: %w", err)
	}
	result.Baseline = *baseline
	if len(baseline.Violations) > 0 {
		return result, fmt.Errorf("%w: %s", ErrBaseline, baseline.Violations[0])
	}

	points := PointsOf(baseline.Attempts)
	singles := make([][]Point, 0, len(points))
	for _, p := range points {
		singles = append(singles, []Point{p})
	}
	result.Points = x.tryAll(ctx, "point", singles, opts.MaxRuns)

	var survivors []Point
	for _, f := range result.Points {
		if f.Verdict == Passed {
			survivors = append(survivors, f.Points...)
		}
	}
	if !opts.SkipPairs {
		pairs, possible := PairsOf(survivors, opts.MaxAttempts, opts.MaxRuns-len(points))
		result.PairsPossible = possible
		result.Pairs = x.tryAll(ctx, "pair", pairs, len(pairs))
	}

	var broken []*Finding
	for _, findings := range [][]Finding{result.Points, result.Pairs} {
		for i := range findings {
			if findings[i].Verdict == Failed {
				broken = append(broken, &findings[i])
			}
		}
	}
	if len(broken) > 0 {
		x.say(fmt.Sprintf("%d broke an invariant; repeating and reducing each", len(broken)))
	}
	result.Failures = make([]Failure, len(broken))
	var wg sync.WaitGroup
	for i, f := range broken {
		wg.Add(1)
		go func() {
			defer wg.Done()
			result.Failures[i] = x.pursue(ctx, f)
		}()
	}
	wg.Wait()
	return result, nil
}

// tryAll runs each combination once, limit of them at most, and returns a
// finding for every one in the order given.
func (x *explorer) tryAll(ctx context.Context, what string, combinations [][]Point, limit int) []Finding {
	findings := make([]Finding, len(combinations))
	n := min(limit, len(combinations))
	if n > 0 {
		x.say(fmt.Sprintf("%d of %d %ss, %d at a time", n, len(combinations), what, x.opts.Parallel))
	}
	next := make(chan int)
	var wg sync.WaitGroup
	for range max(x.opts.Parallel, 1) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				findings[i] = x.try(ctx, combinations[i])
			}
		}()
	}
	for i, points := range combinations {
		if i >= n || ctx.Err() != nil || x.givenUp() {
			findings[i] = Finding{Points: points, Verdict: NotRun}
			continue
		}
		next <- i
	}
	close(next)
	wg.Wait()
	return findings
}

func (x *explorer) try(ctx context.Context, points []Point) Finding {
	faults := faultsOf(points)
	trial, err := x.run(ctx, faults)
	if err != nil {
		return Finding{Points: points, Verdict: Errored, Error: err.Error()}
	}
	return Finding{Points: points, Verdict: judge(faults, trial), Trials: []Trial{*trial}}
}

func (x *explorer) run(ctx context.Context, faults []fault.Fault) (*Trial, error) {
	x.slots <- struct{}{}
	trial, err := x.runner.Run(ctx, faults)
	<-x.slots
	x.mu.Lock()
	defer x.mu.Unlock()
	x.runs++
	if err != nil {
		x.errors++
	}
	return trial, err
}

func (x *explorer) givenUp() bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.errors >= errorLimit
}

func (x *explorer) say(message string) {
	if x.opts.Progress != nil {
		x.opts.Progress(message)
	}
}

// pursue repeats a failure, and if it holds up reduces it and repeats what is
// left. It updates the finding's verdict to what the repeats showed.
func (x *explorer) pursue(ctx context.Context, f *Finding) Failure {
	first, faults := f.Trials[0], faultsOf(f.Points)
	signature := first.signature(faults)
	repeats := x.repeat(ctx, faults)
	f.Trials = append(f.Trials, repeats...)
	failure := Failure{
		Found: f.Points, Faults: faults, Verdict: Failed,
		Violations: first.Violations, RunID: first.RunID, Missed: first.Missed,
		Reproduced: same(repeats, faults, signature), Repeats: len(repeats),
	}
	if failure.Reproduced < failure.Repeats {
		failure.Verdict = Unstable
	} else if len(failure.Faults) > 1 && failure.Repeats == x.opts.Confirm {
		x.reduce(ctx, &failure, signature)
	}
	f.Verdict = failure.Verdict
	return failure
}

// reduce leaves out of a failure the faults it can be had without, if what is
// left then breaks the run the same way every time it is repeated. Everything
// the failure says afterwards comes from a run of those faults, not from the one
// it was found in.
func (x *explorer) reduce(ctx context.Context, f *Failure, signature string) {
	smaller, trial := x.minimize(ctx, f.Faults, signature)
	if trial == nil || trial.Missed != "" {
		// Either there is nothing to leave out, or what is left still has a fault
		// in it that did not take part.
		return
	}
	again := x.repeat(ctx, smaller)
	for _, t := range again {
		if t.Missed != "" {
			return
		}
	}
	if same(again, smaller, signature) != x.opts.Confirm {
		return
	}
	f.Faults, f.Reproduced, f.Repeats = smaller, len(again), len(again)
	f.Violations, f.RunID, f.Missed = trial.Violations, trial.RunID, ""
}

// repeat runs the same faults Confirm times. A repeat that could not be run is
// left out, and so is one that broke nothing without all of its faults having
// fired: neither says anything about the workflow.
func (x *explorer) repeat(ctx context.Context, faults []fault.Fault) []Trial {
	trials := make([]*Trial, x.opts.Confirm)
	var wg sync.WaitGroup
	for i := range trials {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if trial, err := x.run(ctx, faults); err == nil &&
				(trial.Missed == "" || len(trial.Violations) > 0) {
				trials[i] = trial
			}
		}()
	}
	wg.Wait()
	var out []Trial
	for _, t := range trials {
		if t != nil {
			out = append(out, *t)
		}
	}
	return out
}

// same counts the trials of some faults that broke with the given signature.
func same(trials []Trial, faults []fault.Fault, signature string) int {
	n := 0
	for i := range trials {
		if trials[i].signature(faults) == signature {
			n++
		}
	}
	return n
}

// minimize leaves out faults for as long as the run still breaks with the given
// signature. It is delta debugging: try leaving out halves, then
// quarters, down to single faults, starting over whenever something could be
// left out. The result is minimal in that no single remaining fault could be
// removed; a different and smaller set may exist.
//
// It also returns the run that showed the result to be enough, or nil if nothing
// could be left out. A fault that did not fire in it may have to be left out
// yet, so that is no reason to reject a step on the way.
func (x *explorer) minimize(ctx context.Context, faults []fault.Fault,
	signature string) ([]fault.Fault, *Trial) {
	var shown *Trial
	breaks := func(candidate []fault.Fault) bool {
		trial, err := x.run(ctx, candidate)
		if err != nil || trial.signature(candidate) != signature {
			return false
		}
		shown = trial
		return true
	}
	for chunk := (len(faults) + 1) / 2; chunk >= 1 && len(faults) > 1; {
		removed := false
		for start := 0; start < len(faults) && len(faults) > 1 && ctx.Err() == nil; start += chunk {
			candidate := append(append([]fault.Fault{}, faults[:start]...),
				faults[min(start+chunk, len(faults)):]...)
			if len(candidate) > 0 && breaks(candidate) {
				faults, removed = candidate, true
				break
			}
		}
		switch {
		case removed:
			chunk = min(chunk, (len(faults)+1)/2)
		case chunk == 1:
			return faults, shown
		default:
			chunk = (chunk + 1) / 2
		}
	}
	return faults, shown
}

// Minimize takes a set of faults somebody already has, confirms that it breaks
// the workflow, and reduces it. A nil failure means it did not break anything,
// and ErrMissed that it did not and that this proves nothing.
func Minimize(ctx context.Context, runner Runner, faults []fault.Fault, opts Options) (*Failure, int, error) {
	x := newExplorer(runner, opts)
	baseline, err := x.run(ctx, nil)
	if err != nil {
		return nil, x.runs, fmt.Errorf("explore: baseline run: %w", err)
	}
	if len(baseline.Violations) > 0 {
		return nil, x.runs, fmt.Errorf("%w: %s", ErrBaseline, baseline.Violations[0])
	}
	x.say(fmt.Sprintf("running the scenario as given, with %d faults", len(faults)))
	first, err := x.run(ctx, faults)
	if err != nil {
		return nil, x.runs, fmt.Errorf("explore: run the scenario: %w", err)
	}
	if len(first.Violations) == 0 {
		if first.Missed != "" {
			return nil, x.runs, fmt.Errorf("%w: %s", ErrMissed, first.Missed)
		}
		return nil, x.runs, nil
	}
	signature := first.signature(faults)
	failure := &Failure{
		Faults: faults, Verdict: judge(faults, first), Violations: first.Violations,
		RunID: first.RunID, Missed: first.Missed,
	}
	repeats := x.repeat(ctx, faults)
	failure.Repeats, failure.Reproduced = len(repeats), same(repeats, faults, signature)
	if failure.Reproduced < failure.Repeats {
		failure.Verdict = Unstable
		return failure, x.runs, nil
	}
	if failure.Repeats < opts.Confirm {
		return failure, x.runs, ctx.Err()
	}
	x.reduce(ctx, failure, signature)
	return failure, x.runs, ctx.Err()
}
