package explore

import (
	"fmt"

	"github.com/alexou8/relab/internal/fault"
)

// Kind is an instant in an attempt at which something can go wrong.
type Kind string

// The kinds, in the order an attempt reaches them.
const (
	// AfterClaim kills the worker holding a task it has not started.
	AfterClaim Kind = "after-claim"
	// AfterStart kills it on entry to the handler.
	AfterStart Kind = "after-start"
	// BeforeRecord kills it after an effect and before anything recorded it.
	BeforeRecord Kind = "before-record"
	// BeforeAck kills it with the handler finished and every effect recorded,
	// before the task is marked done.
	BeforeAck Kind = "before-ack"
	// Duplicate delivers the task a second time to a live worker.
	Duplicate Kind = "duplicate"
)

// Kinds lists every kind, in order.
var Kinds = []Kind{AfterClaim, AfterStart, BeforeRecord, BeforeAck, Duplicate}

// Point is one place to disturb a run.
type Point struct {
	Task    string `json:"task"`
	Attempt int    `json:"attempt"`
	Kind    Kind   `json:"kind"`
	// Effect is the effect a BeforeRecord point follows, and Protected whether
	// it went through the ledger.
	Effect    string `json:"effect,omitempty"`
	Protected bool   `json:"protected,omitempty"`
}

// Fault is the scenario fault that disturbs the run at this point.
func (p Point) Fault() fault.Fault {
	f := fault.Fault{
		Type:   fault.WorkerCrash,
		Target: fault.Target{Task: p.Task, Attempt: p.Attempt, Effect: p.Effect},
	}
	switch p.Kind {
	case AfterClaim:
		f.At = fault.AfterTaskLease
	case AfterStart:
		f.At = fault.AfterTaskStart
	case BeforeRecord:
		f.At = fault.AfterEffect
	case BeforeAck:
		f.At = fault.BeforeTaskAck
	case Duplicate:
		f.Type, f.At = fault.DuplicateDelivery, fault.BeforeTaskAck
	}
	return f
}

func (p Point) String() string {
	s := fmt.Sprintf("%s attempt %d %s", p.Task, p.Attempt, p.Kind)
	if p.Effect != "" {
		s += " of " + p.Effect
	}
	return s
}

func faultsOf(points []Point) []fault.Fault {
	out := make([]fault.Fault, 0, len(points))
	for _, p := range points {
		out = append(out, p.Fault())
	}
	return out
}

// Attempt is one attempt a baseline run made.
type Attempt struct {
	Task    string
	Number  int
	Effects []Effect
}

// Effect is an effect an attempt performed.
type Effect struct {
	Op        string
	Protected bool
}

// PointsOf derives the crash points of a run from the attempts it made.
//
// The list comes from what the run did rather than from the definition, because
// the definition does not say which handlers have effects, how many, or that a
// step only ever succeeds on its second attempt.
func PointsOf(attempts []Attempt) []Point {
	var points []Point
	for _, a := range attempts {
		for _, kind := range Kinds {
			if kind != BeforeRecord {
				points = append(points, Point{Task: a.Task, Attempt: a.Number, Kind: kind})
				continue
			}
			for _, e := range a.Effects {
				points = append(points, Point{
					Task: a.Task, Attempt: a.Number, Kind: kind, Effect: e.Op, Protected: e.Protected,
				})
			}
		}
	}
	return points
}

// PairsOf lists the pairs of points worth trying together.
//
// It is given only the points that survived alone: a pair containing one that
// broke the run would report the same failure again. A pair is of two tasks, or
// of one task with the second fault on the attempt that recovers from the
// first, which is where a recovery that only works once shows itself. Pairs that
// would use up a task's attempts are left out, since the run failing is then
// what the definition asked for.
//
// The order spreads a truncated list over every combination of tasks instead of
// exhausting the first one. It depends on nothing but the survivors, so a
// larger limit continues a smaller one's list.
//
// At most limit pairs are returned, with the number there are. They are counted
// rather than listed: their number grows with the square of the survivors', and
// a run is only ever given the budget to try a few of them.
func PairsOf(survivors []Point, maxAttempts func(task string) int, limit int) (pairs [][]Point, possible int) {
	var tasks []string
	byTask := map[string][]Point{}
	for _, p := range survivors {
		if byTask[p.Task] == nil {
			tasks = append(tasks, p.Task)
		}
		byTask[p.Task] = append(byTask[p.Task], p)
	}

	// Recovering from a crash during recovery is the likelier thing to be
	// broken, so those groups come first.
	var recoveries []pairGroup
	for _, task := range tasks {
		if g := recoveryPairs(byTask[task], maxAttempts(task)); g.size > 0 {
			recoveries = append(recoveries, g)
			possible += g.size
		}
	}
	// Of two different tasks: every pair, less those within one.
	crossed := len(survivors) * len(survivors)
	for _, task := range tasks {
		crossed -= len(byTask[task]) * len(byTask[task])
	}
	possible += crossed / 2

	want := min(max(limit, 0), possible)
	groups := func(yield func(pairGroup) bool) {
		for _, g := range recoveries {
			if !yield(g) {
				return
			}
		}
		for i, a := range tasks {
			for _, b := range tasks[i+1:] {
				if !yield(crossPairs(byTask[a], byTask[b])) {
					return
				}
			}
		}
	}
	for round := 0; len(pairs) < want; round++ {
		index := 0
		for g := range groups {
			if len(pairs) == want {
				break
			}
			if round < g.size {
				// Start each group somewhere else, or a short list tries the
				// same two kinds on every combination of tasks.
				pairs = append(pairs, g.at((round+index*5)%g.size))
			}
			index++
		}
	}
	return pairs, possible
}

// pairGroup is the pairs of one combination of tasks, none of them built until
// it is asked for.
type pairGroup struct {
	size int
	at   func(i int) []Point
}

func crossPairs(a, b []Point) pairGroup {
	return pairGroup{size: len(a) * len(b), at: func(i int) []Point {
		return []Point{a[i/len(b)], b[i%len(b)]}
	}}
}

// recoveryPairs pairs a crash in a task's last attempt with a second fault in
// the attempt that recovers from it.
func recoveryPairs(points []Point, maxAttempts int) pairGroup {
	last := 0
	for _, p := range points {
		last = max(last, p.Attempt)
	}
	// Second faults, and those of them that can follow a crash once every
	// effect is recorded: the next attempt will not perform a protected one.
	crashes := make([]Point, 0, len(points))
	seconds := make([]Point, 0, len(points))
	afterAck := make([]Point, 0, len(points))
	for _, p := range points {
		if p.Attempt != last {
			continue
		}
		// Only a crash causes the next attempt.
		if p.Kind != Duplicate {
			crashes = append(crashes, p)
		}
		needed := last + 1
		if p.Kind != Duplicate {
			needed++
		}
		if needed > maxAttempts {
			continue
		}
		p.Attempt++
		seconds = append(seconds, p)
		if p.Kind != BeforeRecord || !p.Protected {
			afterAck = append(afterAck, p)
		}
	}
	follow := func(crash Point) []Point {
		if crash.Kind == BeforeAck {
			return afterAck
		}
		return seconds
	}
	g := pairGroup{}
	for _, crash := range crashes {
		g.size += len(follow(crash))
	}
	g.at = func(i int) []Point {
		for _, crash := range crashes {
			next := follow(crash)
			if i < len(next) {
				return []Point{crash, next[i]}
			}
			i -= len(next)
		}
		return nil
	}
	return g
}
