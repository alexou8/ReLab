package explore

import (
	"fmt"
	"slices"
	"strings"

	"github.com/alexou8/relab/internal/fault"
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

// signature identifies what a trial of some faults broke, so that a repeat can be
// recognised as the same failure and not merely another one: which invariants,
// for what, and whether the known window explains it. The same effect repeated
// through a bug and through the window looks the same otherwise, and a failure
// would be confirmed by, or reduced to, something that is none.
func (t *Trial) signature(faults []fault.Fault) string {
	names := make([]string, 0, len(t.Violations))
	for _, v := range t.Violations {
		names = append(names, fmt.Sprintf("%s(%s)", v.Invariant, v.Subject))
	}
	slices.Sort(names)
	broken := strings.Join(slices.Compact(names), ",")
	if len(t.Violations) > 0 && explainedByCrash(faults, t) {
		return string(Hazard) + " " + broken
	}
	return broken
}

// judge decides what one trial of some points means. Failed is provisional: only
// repeating it tells it from Unstable.
func judge(faults []fault.Fault, t *Trial) Verdict {
	switch {
	case len(t.Violations) > 0 && explainedByCrash(faults, t):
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
func explainedByCrash(faults []fault.Fault, t *Trial) bool {
	for _, v := range t.Violations {
		if v.Invariant != NoDuplicateEffects {
			return false
		}
	}
	var crashes []fault.Target
	for i, f := range faults {
		if f.Type == fault.WorkerCrash && f.At == fault.AfterEffect && i < len(t.Fired) && t.Fired[i] {
			crashes = append(crashes, f.Target)
		}
	}
	// A scenario from elsewhere may leave open which attempt or effect it means.
	// Those crashes are used last, for what no other one accounts for.
	open := func(at fault.Target) int {
		n := 0
		for _, unsaid := range []bool{at.Task == "", at.Attempt == 0, at.Effect == ""} {
			if unsaid {
				n++
			}
		}
		return n
	}
	slices.SortStableFunc(crashes, func(a, b fault.Target) int { return open(a) - open(b) })
	for id, executions := range t.Repeated {
		for i, e := range executions {
			if !e.Protected {
				return false
			}
			if i == len(executions)-1 {
				// Nothing came of this one being the last.
				continue
			}
			crash := slices.IndexFunc(crashes, func(at fault.Target) bool {
				return (at.Task == "" || at.Task == id.Task) &&
					(at.Attempt == 0 || at.Attempt == e.Attempt) &&
					(at.Effect == "" || at.Effect == id.Op)
			})
			if crash < 0 {
				return false
			}
			crashes = slices.Delete(crashes, crash, crash+1)
		}
	}
	return len(t.Repeated) > 0
}

func (v Violation) String() string { return fmt.Sprintf("%s: %s", v.Invariant, v.Detail) }
