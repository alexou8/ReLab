package explore

import (
	"fmt"
	"slices"
	"strings"
)

// Verdict is what came of trying a point or a pair.
type Verdict string

// The verdicts.
const (
	// Passed: every invariant held.
	Passed Verdict = "pass"
	// Hazard: an effect was repeated because the worker died between performing
	// it and recording it. That is the documented limit of at-least-once
	// delivery, and only the downstream can close it.
	Hazard Verdict = "hazard"
	// Failed: an invariant was broken, and was broken again every time.
	Failed Verdict = "fail"
	// Unstable: an invariant was broken and then, with nothing changed, held.
	Unstable Verdict = "unstable"
	// NotReached: a fault never fired, so nothing was learned.
	NotReached Verdict = "not-reached"
	// NotRun: the run limit was used up first.
	NotRun Verdict = "not-run"
	// Errored: the experiment could not be carried out.
	Errored Verdict = "error"
)

// The invariants a run is held to.
const (
	RunCompletes       = "run_completes"
	NoLostTasks        = "no_lost_tasks"
	NoDuplicateEffects = "no_duplicate_effects"
	// JournalSound covers the gapless sequence, the legality of every
	// transition, and agreement with the state tables and artifacts.
	JournalSound = "journal_sound"
)

// Violation is a broken invariant.
type Violation struct {
	Invariant string `json:"invariant"`
	Detail    string `json:"detail"`
	// Subject is what it was broken for, such as the effect that was repeated.
	// Unlike Detail it reads the same in every run that breaks the same way.
	Subject string `json:"-"`
}

// Trial is one run and what it broke.
type Trial struct {
	RunID      string      `json:"run_id"`
	Violations []Violation `json:"violations,omitempty"`
	// Missed describes the faults that never fired.
	Missed string `json:"missed,omitempty"`
	// Fired says, for each fault asked for, whether the journal has it where it
	// was aimed.
	Fired []bool `json:"-"`
	// Repeated has every execution, in the order they began, of each effect that
	// happened more than once.
	Repeated map[EffectID][]Execution `json:"-"`
	// Attempts is what the run did, for deriving points from.
	Attempts []Attempt `json:"-"`
}

// EffectID names an effect within a workflow.
type EffectID struct{ Task, Op string }

// Execution is one time an effect happened.
type Execution struct {
	Attempt int
	// Protected says that this one went through the ledger. A handler may perform
	// the same effect with Do in one attempt and around it in the next.
	Protected bool
}

// signature identifies a failure by which invariants it broke and for what, so
// that a repeat can be recognised as the same failure and not merely another one.
func (t *Trial) signature() string {
	names := make([]string, 0, len(t.Violations))
	for _, v := range t.Violations {
		names = append(names, fmt.Sprintf("%s(%s)", v.Invariant, v.Subject))
	}
	slices.Sort(names)
	return strings.Join(slices.Compact(names), ",")
}

// judge decides what one trial of some points means. Failed is provisional: only
// repeating it tells it from Unstable.
func judge(points []Point, t *Trial) Verdict {
	switch {
	case len(t.Violations) > 0 && explainedByCrash(points, t):
		return Hazard
	case len(t.Violations) > 0:
		return Failed
	case t.Missed != "":
		return NotReached
	default:
		return Passed
	}
}

// explainedByCrash reports whether a trial broke nothing but the promise no
// ledger can keep: every time an effect happened that was to happen again, the
// worker was killed between performing and recording it. It goes by what the run
// did. The points were derived from the clean run, and an attempt that recovers
// from a crash may do something else; nor does a crash excuse anything that the
// journal does not have, or that another attempt repeated.
//
// An execution outside the ledger is never excused. Its repeat has a remedy, and
// the remedy is Do.
func explainedByCrash(points []Point, t *Trial) bool {
	for _, v := range t.Violations {
		if v.Invariant != NoDuplicateEffects {
			return false
		}
	}
	type place struct {
		effect  EffectID
		attempt int
	}
	crashes := map[place]int{}
	for i, p := range points {
		if p.Kind == BeforeRecord && i < len(t.Fired) && t.Fired[i] {
			crashes[place{EffectID{p.Task, p.Effect}, p.Attempt}]++
		}
	}
	for id, executions := range t.Repeated {
		for i, e := range executions {
			if !e.Protected {
				return false
			}
			if i == len(executions)-1 {
				// Nothing came of this one being the last.
				continue
			}
			at := place{id, e.Attempt}
			if crashes[at] == 0 {
				return false
			}
			crashes[at]--
		}
	}
	return len(t.Repeated) > 0
}

func (v Violation) String() string { return fmt.Sprintf("%s: %s", v.Invariant, v.Detail) }
