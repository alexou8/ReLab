package explore

import (
	"cmp"
	"fmt"
	"slices"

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
// exhausting the first one. It depends on nothing but the arguments.
func PairsOf(survivors []Point, maxAttempts func(task string) int) [][]Point {
	type group struct{ a, b string }
	var order []group
	groups := map[group][][]Point{}
	add := func(g group, pair []Point) {
		if _, ok := groups[g]; !ok {
			order = append(order, g)
		}
		groups[g] = append(groups[g], pair)
	}

	last := map[string]int{}
	for _, p := range survivors {
		last[p.Task] = max(last[p.Task], p.Attempt)
	}
	for i, a := range survivors {
		for _, b := range survivors[i+1:] {
			if a.Task != b.Task {
				add(group{a.Task, b.Task}, []Point{a, b})
			}
		}
	}
	for _, a := range survivors {
		// Only a crash causes the next attempt, and only of the last attempt
		// the task needed.
		if a.Kind == Duplicate || a.Attempt != last[a.Task] {
			continue
		}
		for _, b := range survivors {
			if b.Task != a.Task || b.Attempt != a.Attempt {
				continue
			}
			if b.Kind == BeforeRecord && b.Protected && a.Kind == BeforeAck {
				// The effect is recorded, so the next attempt will not perform it.
				continue
			}
			b.Attempt++
			needed := b.Attempt
			if b.Kind != Duplicate {
				needed++
			}
			if needed > maxAttempts(a.Task) {
				continue
			}
			add(group{a.Task, a.Task}, []Point{a, b})
		}
	}

	// Recovering from a crash during recovery is the likelier thing to be
	// broken, so those groups come first.
	slices.SortStableFunc(order, func(x, y group) int {
		return cmp.Compare(btoi(x.a != x.b), btoi(y.a != y.b))
	})
	for i, g := range order {
		// Start each group somewhere else, or a short list tries the same two
		// kinds on every combination of tasks.
		pairs := groups[g]
		shift := (i * 5) % len(pairs)
		groups[g] = append(slices.Clone(pairs[shift:]), pairs[:shift]...)
	}
	var out [][]Point
	for round := 0; ; round++ {
		took := false
		for _, g := range order {
			if round < len(groups[g]) {
				out = append(out, groups[g][round])
				took = true
			}
		}
		if !took {
			return out
		}
	}
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}
