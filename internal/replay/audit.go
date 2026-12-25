package replay

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"sort"

	"github.com/alexou8/relab/internal/event"
)

// Audit checks that a journal describes a history that could have happened.
//
// Reduce answers "what state do these events add up to", and it will fold a
// TASK_SUCCEEDED for a task nobody ever started without complaint. Audit
// answers the question before that one: whether each event was possible when it
// was written. It replays the lifecycle the engine enforces — a task is
// scheduled, claimed, started and settled, attempts advance by one, a dependent
// is released only when its dependencies have succeeded — and reports every
// event that breaks it, each with its sequence number and in sequence order, so
// the first finding is the earliest point at which the history stops making
// sense.
//
// Like Reduce it is pure. It never consults the database, so it cannot excuse
// an event because a table happens to agree with it; Reconcile makes that
// comparison separately.
func Audit(events []event.Event) []Divergence {
	a := &auditor{tasks: map[string]*auditedTask{}, status: ""}
	for _, evt := range events {
		a.seq = evt.Seq
		if a.closed {
			a.illegal("run", "no event after the terminal one", string(evt.Type),
				"a run's terminal event is its last, or a finished run's history can change")
		}
		if err := a.observe(evt); err != nil {
			a.found = append(a.found, Divergence{
				Seq: evt.Seq, Category: CategoryState, Subject: subjectOf(evt),
				Expected: "a payload this build can read", Actual: err.Error(),
			})
		}
	}
	a.finish()
	return a.found
}

type auditedTask struct {
	status  string
	attempt int
	// expired records that the current attempt's lease was reported expired,
	// which is the only thing that lets a held task be taken back.
	expired bool
}

type auditor struct {
	found  []Divergence
	tasks  map[string]*auditedTask
	seq    int64
	status string
	// taskCount is what RUN_QUEUED declared. It is how a journal can be seen to
	// be missing a task that never produced an event.
	taskCount int
	anyStart  bool
	closed    bool
}

func subjectOf(evt event.Event) string {
	if evt.TaskName != "" {
		return evt.TaskName
	}
	return "run"
}

func (a *auditor) illegal(subject, expected, actual, detail string) {
	a.found = append(a.found, Divergence{
		Seq: a.seq, Category: CategoryIllegalTransition, Subject: subject,
		Expected: expected, Actual: actual, Detail: detail,
	})
}

func (a *auditor) task(name string) *auditedTask {
	t, ok := a.tasks[name]
	if !ok {
		t = &auditedTask{status: TaskPending}
		a.tasks[name] = t
	}
	return t
}

// from reports an event that arrived while the task was in a state it cannot
// follow.
func (a *auditor) from(evt event.Event, t *auditedTask, allowed ...string) {
	if slices.Contains(allowed, t.status) {
		return
	}
	a.illegal(evt.TaskName, fmt.Sprintf("%s only from %v", evt.Type, allowed),
		"the task was "+t.status, "")
}

// attempt reports an event that belongs to an attempt other than the one in
// progress.
func (a *auditor) attempt(evt event.Event, want, got int, detail string) {
	if want == got {
		return
	}
	a.found = append(a.found, Divergence{
		Seq: a.seq, Category: CategoryAttemptCount, Subject: evt.TaskName,
		Expected: fmt.Sprintf("%s for attempt %d", evt.Type, want),
		Actual:   fmt.Sprintf("attempt %d", got), Detail: detail,
	})
}

//nolint:gocyclo // one case per event type, as in the reducer
func (a *auditor) observe(evt event.Event) error {
	if evt.Seq == 1 && evt.Type != event.RunCreated {
		a.illegal("run", string(event.RunCreated), string(evt.Type), "a journal begins with the run's creation")
	}
	switch evt.Type {
	case event.RunCreated:
		if evt.Seq != 1 {
			a.illegal("run", "one RUN_CREATED, first", "a second one", "")
		}
		a.status = StatusCreated

	case event.RunQueued:
		var p event.RunQueuedPayload
		if err := event.Decode(evt.Payload, &p); err != nil {
			return err
		}
		a.runFrom(evt, StatusCreated)
		a.status, a.taskCount = StatusQueued, p.TaskCount

	case event.RunStarted:
		a.runFrom(evt, StatusQueued)
		if !a.anyStart {
			a.illegal("run", "RUN_STARTED after a task started", "no task had", "")
		}
		a.status = StatusRunning

	case event.RunSucceeded:
		var p event.RunSucceededPayload
		if err := event.Decode(evt.Payload, &p); err != nil {
			return err
		}
		a.runFrom(evt, StatusQueued, StatusRunning)
		succeeded, _ := a.settled()
		if succeeded != a.taskCount || p.TasksSucceeded != a.taskCount {
			a.illegal("run", fmt.Sprintf("RUN_SUCCEEDED once all %d tasks have", a.taskCount),
				fmt.Sprintf("%d had, and the event claims %d", succeeded, p.TasksSucceeded),
				"the run reported success over work that was not done")
		}
		a.status, a.closed = StatusSucceeded, true

	case event.RunFailed:
		a.runFrom(evt, StatusQueued, StatusRunning)
		succeeded, dead := a.settled()
		if dead == 0 || succeeded+dead != a.taskCount {
			a.illegal("run", "RUN_FAILED once every task is settled and one is dead",
				fmt.Sprintf("%d succeeded and %d dead of %d", succeeded, dead, a.taskCount), "")
		}
		a.status, a.closed = StatusFailed, true

	case event.RunCancelled:
		a.status, a.closed = StatusCancelled, true

	case event.TaskScheduled:
		var p event.TaskScheduledPayload
		if err := event.Decode(evt.Payload, &p); err != nil {
			return err
		}
		t := a.task(evt.TaskName)
		a.from(evt, t, TaskPending, TaskRetrying)
		a.attempt(evt, t.attempt, p.Attempt, "")
		for _, dep := range p.DependsOn {
			if d, ok := a.tasks[dep]; !ok || d.status != TaskSucceeded {
				a.illegal(evt.TaskName, "scheduled after "+dep+" succeeded", dep+" had not",
					"the fan-in barrier released early")
			}
		}
		t.status = TaskReady

	case event.TaskLeased:
		var p event.TaskLeasedPayload
		if err := event.Decode(evt.Payload, &p); err != nil {
			return err
		}
		t := a.task(evt.TaskName)
		a.from(evt, t, TaskReady)
		a.attempt(evt, t.attempt+1, p.Attempt,
			"every claim consumes one attempt, so the events of the missing one are gone")
		t.status, t.attempt, t.expired = TaskLeased, p.Attempt, false

	case event.TaskStarted:
		var p event.TaskStartedPayload
		if err := event.Decode(evt.Payload, &p); err != nil {
			return err
		}
		t := a.task(evt.TaskName)
		a.from(evt, t, TaskLeased)
		a.attempt(evt, t.attempt, p.Attempt, "")
		t.status, a.anyStart = TaskRunning, true

	case event.TaskSucceeded:
		var p event.TaskSucceededPayload
		if err := event.Decode(evt.Payload, &p); err != nil {
			return err
		}
		t := a.task(evt.TaskName)
		a.from(evt, t, TaskRunning)
		a.attempt(evt, t.attempt, p.Attempt, "")
		t.status = TaskSucceeded

	case event.TaskFailed:
		var p event.TaskFailedPayload
		if err := event.Decode(evt.Payload, &p); err != nil {
			return err
		}
		t := a.task(evt.TaskName)
		// LEASED as well: an attempt can fail before its handler is entered.
		a.from(evt, t, TaskLeased, TaskRunning)
		a.attempt(evt, t.attempt, p.Attempt, "")
		t.status = TaskFailed

	case event.TaskRetryScheduled:
		var p event.TaskRetryScheduledPayload
		if err := event.Decode(evt.Payload, &p); err != nil {
			return err
		}
		t := a.task(evt.TaskName)
		a.from(evt, t, TaskFailed)
		a.attempt(evt, t.attempt, p.Attempt, "")
		t.status = TaskRetrying

	case event.TaskLeaseExpired:
		var p event.TaskLeaseExpiredPayload
		if err := event.Decode(evt.Payload, &p); err != nil {
			return err
		}
		t := a.task(evt.TaskName)
		a.from(evt, t, TaskLeased, TaskRunning)
		a.attempt(evt, t.attempt, p.Attempt, "")
		t.expired = true

	case event.TaskRequeued:
		var p event.TaskRequeuedPayload
		if err := event.Decode(evt.Payload, &p); err != nil {
			return err
		}
		t := a.task(evt.TaskName)
		a.from(evt, t, TaskLeased, TaskRunning)
		a.attempt(evt, t.attempt, p.Attempt, "")
		if !t.expired {
			a.illegal(evt.TaskName, "requeued after its lease expired", "no expiry was recorded",
				"nothing else may take a task from the worker holding it")
		}
		t.status = TaskReady

	case event.TaskDeadLettered:
		var p event.TaskDeadLetteredPayload
		if err := event.Decode(evt.Payload, &p); err != nil {
			return err
		}
		t := a.task(evt.TaskName)
		a.attempt(evt, t.attempt, p.Attempts, "")
		if t.status != TaskLeased && t.status != TaskRunning || !t.expired {
			// A task that was never scheduled is dead-lettered when something
			// upstream of it is.
			a.from(evt, t, TaskFailed, TaskPending, TaskReady, TaskRetrying)
		}
		t.status = TaskDead

	case event.FaultInjected:
		var p event.FaultInjectedPayload
		if err := event.Decode(evt.Payload, &p); err != nil {
			return err
		}
		a.reached(evt, p.Attempt)

	case event.SideEffectSkipped:
		var p event.SideEffectSkippedPayload
		if err := event.Decode(evt.Payload, &p); err != nil {
			return err
		}
		// Not tied to the current attempt or status: a duplicate delivery and a
		// worker that has lost its lease both reach the ledger late.
		a.reached(evt, p.Attempt)
	}
	return nil
}

func (a *auditor) runFrom(evt event.Event, allowed ...string) {
	if slices.Contains(allowed, a.status) {
		return
	}
	a.illegal("run", fmt.Sprintf("%s only from %v", evt.Type, allowed), "the run was "+a.status, "")
}

// reached reports an event attributed to an attempt that had not happened yet.
func (a *auditor) reached(evt event.Event, attempt int) {
	if t := a.task(evt.TaskName); attempt > t.attempt {
		a.attempt(evt, t.attempt, attempt, "the event names an attempt no worker had claimed")
	}
}

func (a *auditor) settled() (succeeded, dead int) {
	for _, t := range a.tasks {
		switch t.status {
		case TaskSucceeded:
			succeeded++
		case TaskDead:
			dead++
		}
	}
	return succeeded, dead
}

// finish looks for the one thing no individual event can show: that the journal
// stops too soon. The engine closes a run in the transaction that settles its
// last task, so a history in which every task is settled and the run is not has
// lost its end.
func (a *auditor) finish() {
	if a.closed || a.taskCount == 0 {
		return
	}
	if succeeded, dead := a.settled(); succeeded+dead == a.taskCount {
		a.found = append(a.found, missingTerminal(a.seq+1,
			fmt.Sprintf("all %d tasks are settled and the journal ends", a.taskCount)))
	}
}

func missingTerminal(seq int64, actual string) Divergence {
	return Divergence{
		Seq: seq, Category: CategoryMissingTerminal, Subject: "run",
		Expected: "a terminal event", Actual: actual,
		Detail: "the engine closes a run in the same transaction that settles its last task, " +
			"so the end of this history has been lost",
	}
}

// Stored is what the state tables say about a run, for comparison against its
// journal.
type Stored struct {
	Status string
	// EventSeq is the run row's counter: how many events were ever written.
	EventSeq int64
	Tasks    []StoredTask
}

// StoredTask is one row of the tasks table, with its rows in task_attempts.
type StoredTask struct {
	Name     string
	Status   string
	Attempt  int
	Output   json.RawMessage
	Attempts []int
}

// Reconcile compares a journal with the state tables written in the same
// transactions.
//
// It is what catches a journal that is internally consistent and still not the
// whole story: one with its tail removed, or a task row changed by hand. Each
// divergence carries the sequence number of the evidence — where the missing
// event should have been, or the last thing the journal said about the task.
func Reconcile(events []event.Event, state *RunState, stored Stored) []Divergence {
	var out []Divergence
	endLost := (&RunState{Status: stored.Status}).Terminal() && !state.Terminal()
	switch {
	case endLost:
		out = append(out, missingTerminal(state.LastSeq+1,
			fmt.Sprintf("the run row says %s and the journal ends at %d", stored.Status, state.LastSeq)))
	case stored.EventSeq != state.LastSeq:
		out = append(out, Divergence{
			Seq: min(stored.EventSeq, state.LastSeq) + 1, Category: CategoryMissingEvent, Subject: "run",
			Expected: fmt.Sprintf("%d events, by the run's own counter", stored.EventSeq),
			Actual:   fmt.Sprint(state.LastSeq),
		})
	}
	// With the end lost the statuses differ because of it, and that is reported.
	if stored.Status != state.Status && !endLost {
		out = append(out, Divergence{
			Seq: state.LastSeq, Category: CategoryTerminalState, Subject: "run",
			Expected: stored.Status, Actual: state.Status,
			Detail: "the run row and the journal disagree about how the run stands",
		})
	}

	last, started := taskEvidence(events)
	out = append(out, taskMembership(events, state, stored, last)...)
	for _, row := range stored.Tasks {
		t, ok := state.Tasks[row.Name]
		if !ok {
			t = &TaskState{Name: row.Name, Status: TaskPending}
		}
		at := last[row.Name]
		if stored.EventSeq > state.LastSeq {
			// The tail is missing, so a row that is ahead of the journal is
			// ahead because of it, not because of the last event there is.
			at = state.LastSeq + 1
		}
		add := func(c Category, expected, actual, detail string) {
			out = append(out, Divergence{
				Seq: at, Category: c, Subject: row.Name,
				Expected: expected, Actual: actual, Detail: detail,
			})
		}
		// Cancelling a run ends its unfinished tasks without narrating each, so
		// for those the row is legitimately ahead of the journal.
		cancelled := stored.Status == StatusCancelled && t.Status != TaskSucceeded && row.Status != TaskSucceeded
		if row.Status != t.Status && !cancelled {
			add(CategoryState, row.Status, t.Status, "the tasks table and the journal disagree")
		}
		if row.Attempt != t.Attempts {
			add(CategoryAttemptCount, fmt.Sprint(row.Attempt), fmt.Sprint(t.Attempts),
				"the tasks table and the journal disagree")
		}
		if !slices.Equal(row.Attempts, started[row.Name]) {
			add(CategoryAttemptCount, fmt.Sprintf("started attempts %v", row.Attempts),
				fmt.Sprintf("%v", started[row.Name]), "task_attempts and the TASK_STARTED events disagree")
		}
		if row.Status == TaskSucceeded && t.Status == TaskSucceeded && !sameJSON(row.Output, t.Output) {
			add(CategoryState, "output "+string(row.Output), string(t.Output),
				"the stored output is not the one the journal recorded")
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out
}

// taskMembership compares which tasks there are. A row that has been deleted
// cannot disagree with anything, and its attempts are deleted along with it, so
// comparing the rows that are left would find nothing.
func taskMembership(events []event.Event, state *RunState, stored Stored, last map[string]int64) []Divergence {
	var out []Divergence
	rows := map[string]bool{}
	for _, row := range stored.Tasks {
		rows[row.Name] = true
	}
	for _, name := range state.TaskNames() {
		if !rows[name] {
			out = append(out, Divergence{
				Seq: last[name], Category: CategoryState, Subject: name,
				Expected: "no row in the tasks table", Actual: state.Tasks[name].Status,
				Detail: "the journal has a task the tasks table does not",
			})
		}
	}
	// A task still waiting for its dependencies has a row and no event, so only
	// the number declared when the run was queued can show that one is missing
	// or was added.
	for _, evt := range events {
		var p event.RunQueuedPayload
		if evt.Type != event.RunQueued || event.Decode(evt.Payload, &p) != nil {
			continue
		}
		if have := len(stored.Tasks) + len(out); have != p.TaskCount {
			out = append(out, Divergence{
				Seq: state.LastSeq, Category: CategoryState, Subject: "run",
				Expected: fmt.Sprintf("%d rows in the tasks table", len(stored.Tasks)),
				Actual:   fmt.Sprintf("%d tasks queued at seq %d", p.TaskCount, evt.Seq),
				Detail:   "the tasks table and the journal disagree about how many tasks there are",
			})
		}
		break
	}
	return out
}

// taskEvidence returns the last sequence number mentioning each task and the
// attempts each was started under.
func taskEvidence(events []event.Event) (last map[string]int64, started map[string][]int) {
	last, started = map[string]int64{}, map[string][]int{}
	for _, evt := range events {
		if evt.TaskName == "" {
			continue
		}
		last[evt.TaskName] = evt.Seq
		if evt.Type != event.TaskStarted {
			continue
		}
		var p event.TaskStartedPayload
		if err := event.Decode(evt.Payload, &p); err == nil {
			started[evt.TaskName] = append(started[evt.TaskName], p.Attempt)
		}
	}
	return last, started
}

// sameJSON compares decoded values: a jsonb column reorders keys and spacing,
// and neither is a change to what was stored.
func sameJSON(a, b json.RawMessage) bool {
	if isNull(a) || isNull(b) {
		return isNull(a) == isNull(b)
	}
	return bytes.Equal(canonicalJSON(a), canonicalJSON(b))
}

func isNull(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) == 0 || string(raw) == "null"
}

func canonicalJSON(raw json.RawMessage) []byte {
	dec := json.NewDecoder(bytes.NewReader(raw))
	// Decoding a number as float64 would make two different large integers
	// compare equal.
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return raw
	}
	out, err := json.Marshal(v)
	if err != nil {
		return raw
	}
	return out
}
