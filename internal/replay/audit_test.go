package replay_test

import (
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/event"
	"github.com/alexou8/relab/internal/replay"
)

// recoveredRun is a one-task run whose first worker was lost and whose second
// attempt failed once before the third succeeded: every way back to READY.
func recoveredRun(t *testing.T) *journal {
	return newJournal(t).
		add(event.RunCreatedPayload{WorkflowName: "wf", WorkflowVersion: 1, Seed: 42}, "").
		add(event.TaskScheduledPayload{}, "only").
		add(event.RunQueuedPayload{TaskCount: 1}, "").
		add(event.TaskLeasedPayload{Attempt: 1}, "only").
		add(event.TaskStartedPayload{Attempt: 1}, "only").
		add(event.RunStartedPayload{}, "").
		add(event.FaultInjectedPayload{FaultType: "worker-crash", Rule: 1, Attempt: 1}, "only").
		add(event.WorkerLostPayload{}, "").
		add(event.TaskLeaseExpiredPayload{Attempt: 1}, "only").
		add(event.TaskRequeuedPayload{Attempt: 1, NextAttempt: 2}, "only").
		add(event.TaskLeasedPayload{Attempt: 2}, "only").
		add(event.TaskStartedPayload{Attempt: 2}, "only").
		add(event.TaskFailedPayload{Attempt: 2}, "only").
		add(event.TaskRetryScheduledPayload{Attempt: 2, NextAttempt: 3}, "only").
		add(event.TaskScheduledPayload{Attempt: 2}, "only").
		add(event.TaskLeasedPayload{Attempt: 3}, "only").
		add(event.TaskStartedPayload{Attempt: 3}, "only").
		add(event.TaskSucceededPayload{Attempt: 3}, "only").
		add(event.RunSucceededPayload{TasksSucceeded: 1}, "")
}

func TestAuditAcceptsHistoriesTheEngineCanProduce(t *testing.T) {
	deadLettered := newJournal(t).
		add(event.RunCreatedPayload{Seed: 1}, "").
		add(event.TaskScheduledPayload{}, "first").
		add(event.RunQueuedPayload{TaskCount: 2}, "").
		add(event.TaskLeasedPayload{Attempt: 1}, "first").
		add(event.TaskStartedPayload{Attempt: 1}, "first").
		add(event.RunStartedPayload{}, "").
		add(event.TaskFailedPayload{Attempt: 1}, "first").
		add(event.TaskDeadLetteredPayload{Attempts: 1}, "first").
		add(event.TaskDeadLetteredPayload{Attempts: 0}, "second").
		add(event.RunFailedPayload{}, "")
	cancelled := newJournal(t).
		add(event.RunCreatedPayload{Seed: 1}, "").
		add(event.TaskScheduledPayload{}, "first").
		add(event.RunQueuedPayload{TaskCount: 2}, "").
		add(event.TaskLeasedPayload{Attempt: 1}, "first").
		add(event.RunCancelledPayload{}, "")

	for name, j := range map[string]*journal{
		"succeeded": successfulRun(t), "recovered": recoveredRun(t),
		"dead-lettered": deadLettered, "cancelled while a task was held": cancelled,
	} {
		if found := replay.Audit(j.events); len(found) != 0 {
			t.Errorf("%s: a legitimate history was reported as impossible: %v", name, found)
		}
	}
	// Every prefix is a run that is still going, except where all of its tasks
	// are settled: that is the shape of a journal whose end was lost.
	j := recoveredRun(t)
	for n := 1; n < len(j.events)-1; n++ {
		if found := replay.Audit(j.events[:n]); len(found) != 0 {
			t.Errorf("the first %d events are a run in progress, reported as %v", n, found)
		}
	}
}

// renumber closes the gap left by removing events, which is what makes the
// removal invisible to a sequence check.
func renumber(events []event.Event) []event.Event {
	out := make([]event.Event, len(events))
	for i, e := range events {
		e.Seq = int64(i + 1)
		out[i] = e
	}
	return out
}

func without(events []event.Event, seqs ...int64) []event.Event {
	var out []event.Event
	for _, e := range events {
		drop := false
		for _, s := range seqs {
			drop = drop || e.Seq == s
		}
		if !drop {
			out = append(out, e)
		}
	}
	return renumber(out)
}

func TestAuditNamesTheFirstOffendingEvent(t *testing.T) {
	succeeded := successfulRun(t).events
	recovered := recoveredRun(t).events

	early := successfulRun(t)
	early.events[7].Payload = mustEncode(t, event.TaskScheduledPayload{DependsOn: []string{"other"}})

	for _, tc := range []struct {
		name     string
		events   []event.Event
		seq      int64
		category replay.Category
	}{
		{"the terminal event is missing", succeeded[:11], 12, replay.CategoryMissingTerminal},
		{"a task succeeded without being started", without(succeeded, 5), 5, replay.CategoryIllegalTransition},
		{"a task was started without being claimed", without(succeeded, 4), 4, replay.CategoryIllegalTransition},
		{"a whole attempt is missing", without(recovered, 11, 12, 13, 14, 15), 11, replay.CategoryAttemptCount},
		{"a lease was taken back without expiring", without(recovered, 9), 9, replay.CategoryIllegalTransition},
		{"a retry without a failure", without(recovered, 13), 13, replay.CategoryIllegalTransition},
		{"the run succeeded with a task unfinished", without(succeeded, 11), 11, replay.CategoryIllegalTransition},
		{"a dependent ran before its dependency", early.events, 8, replay.CategoryIllegalTransition},
		{"an event follows the terminal one",
			append(append([]event.Event{}, succeeded...), event.Event{Seq: 13, Type: event.RunCancelled}),
			13, replay.CategoryIllegalTransition},
	} {
		found := replay.Audit(tc.events)
		if len(found) == 0 {
			t.Errorf("%s: the audit reported nothing", tc.name)
			continue
		}
		if found[0].Seq != tc.seq || found[0].Category != tc.category {
			t.Errorf("%s: first finding is %s at seq %d, want %s at seq %d (%v)",
				tc.name, found[0].Category, found[0].Seq, tc.category, tc.seq, found)
		}
	}
}

func mustEncode(t *testing.T, p event.Payload) []byte {
	t.Helper()
	raw, err := event.Encode(p)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// TestAuditRunFindsDamageInTheDatabase tampers with real runs. Re-reducing the
// journal and comparing it with itself, which is what `relab replay --diff`
// did, reports a match for every one of these.
func TestAuditRunFindsDamageInTheDatabase(t *testing.T) {
	h := newHarness(t)

	for _, tc := range []struct {
		name     string
		damage   string
		category replay.Category
		// lastSeq offsets the expected sequence number from the journal's end.
		fromEnd int64
	}{
		{"the terminal event was deleted",
			`DELETE FROM events WHERE run_id = $1 AND seq = (SELECT max(seq) FROM events WHERE run_id = $1)`,
			replay.CategoryMissingTerminal, 0},
		{"the last two events were deleted",
			`DELETE FROM events WHERE run_id = $1 AND seq > (SELECT max(seq) - 2 FROM events WHERE run_id = $1)`,
			replay.CategoryMissingTerminal, -1},
		{"a task row was changed",
			`UPDATE tasks SET output_ref = '{"rows": 999}' WHERE run_id = $1 AND task_name = 'consume'`,
			replay.CategoryState, -1},
		{"an attempt was erased",
			`DELETE FROM task_attempts WHERE task_id IN
			   (SELECT id FROM tasks WHERE run_id = $1 AND task_name = 'consume')`,
			replay.CategoryAttemptCount, -1},
		{"a task was deleted, and its attempts with it",
			`DELETE FROM tasks WHERE run_id = $1 AND task_name = 'consume'`,
			replay.CategoryState, -1},
		{"a task was added that was never queued",
			`INSERT INTO tasks (id, run_id, task_name, status, attempt, max_attempts, scheduled_at, idempotency_key)
			 SELECT gen_random_uuid(), run_id, 'intruder', 'PENDING', 0, 1, now(), 'intruder'
			 FROM tasks WHERE run_id = $1 AND task_name = 'consume'`,
			replay.CategoryState, 0},
		{"an artifact was added for a task that never ran",
			`INSERT INTO artifacts (id, run_id, task_name, name, sha256, size, content_type)
			 VALUES (gen_random_uuid(), $1, 'intruder', 'a', repeat('0', 64), 1, 'text/plain')`,
			replay.CategoryArtifactHash, 0},
		{"the run row was reopened",
			`UPDATE runs SET status = 'RUNNING', completed_at = NULL WHERE id = $1`,
			replay.CategoryTerminalState, 0},
	} {
		run := h.start()
		h.drive(run)
		state, report, err := replay.AuditRun(h.ctx, h.db, run)
		if err != nil {
			t.Fatalf("%s: audit before the damage: %v", tc.name, err)
		}
		if !report.Match() {
			t.Fatalf("%s: an undamaged run does not audit clean: %v", tc.name, report.Divergences)
		}
		end := state.LastSeq

		damage(t, h, run, tc.damage)
		_, report, err = replay.AuditRun(h.ctx, h.db, run)
		if err != nil {
			t.Fatalf("%s: audit: %v", tc.name, err)
		}
		if report.Match() {
			t.Errorf("%s: the audit reported a match", tc.name)
			continue
		}
		first, seq := report.Divergences[0], end+tc.fromEnd
		if tc.category == replay.CategoryArtifactHash {
			seq = 0 // no event is about an artifact alone
		}
		if first.Category != tc.category || first.Seq != seq {
			t.Errorf("%s: first finding is %s, want %s at seq %d", tc.name, first, tc.category, seq)
		}
	}
}

// damage runs one statement with the journal's append-only trigger disabled,
// standing in for whatever a database with no such trigger could suffer.
func damage(t *testing.T, h *harness, run uuid.UUID, statement string) {
	t.Helper()
	if _, err := h.db.Conn().Exec(h.ctx, `ALTER TABLE events DISABLE TRIGGER ALL`); err != nil {
		t.Fatalf("disable triggers: %v", err)
	}
	if _, err := h.db.Conn().Exec(h.ctx, statement, run); err != nil {
		t.Fatalf("damage: %v", err)
	}
}

func TestDivergencePrintsItsSequenceNumber(t *testing.T) {
	d := replay.Divergence{Seq: 7, Category: replay.CategoryMissingTerminal, Subject: "run"}
	if !strings.HasPrefix(d.String(), "seq 7") {
		t.Fatalf("%q does not lead with where to look", d)
	}
}
