package engine

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/google/uuid"
)

// holds is what a process is executing, by the lease it does it under. The
// executor adds an entry when it takes an attempt on and removes that entry when
// it is through with it; whoever renews the leases works from what is there.
type holds struct {
	mu      sync.Mutex
	byLease map[Lease]*hold
	// stopped, when set, is why nothing may be executed here any longer.
	stopped error
}

// hold is one attempt in execution.
type hold struct {
	runID  uuid.UUID
	cancel context.CancelCauseFunc
	stage  stage
}

// stage is how far an attempt has come, as far as its lease is concerned.
type stage int

const (
	// executing: the lease is needed, and without it there is no point going on.
	executing stage = iota
	// recording: the outcome is being stored. The lease is still needed, but the
	// store decides whether it was held, and a renewal that finds it gone may
	// only have come second.
	recording
	// recorded: the lease has served its purpose. A fault may still have the
	// executor deliver the task again, for as long as the run is not cancelled.
	recorded
)

func newHolds() *holds { return &holds{byLease: map[Lease]*hold{}} }

// add takes an attempt on. remove is for whoever added it, once.
func (h *holds) add(lease Lease, runID uuid.UUID, cancel context.CancelCauseFunc) (entry *hold, remove func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	entry = &hold{runID: runID, cancel: cancel}
	if h.stopped != nil {
		cancel(h.stopped)
	}
	h.byLease[lease] = entry
	return entry, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(h.byLease, lease)
	}
}

func (h *holds) reach(entry *hold, s stage) {
	h.mu.Lock()
	defer h.mu.Unlock()
	entry.stage = s
}

// lost stops an attempt whose lease could not be renewed, if it still is at the
// stage where that means anything. It reports whether it did.
func (h *holds) lost(lease Lease) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	entry := h.byLease[lease]
	if entry == nil || entry.stage != executing {
		return false
	}
	entry.cancel(ErrLeaseLost)
	return true
}

// delivering returns the runs of the attempts that are recorded and not over.
func (h *holds) delivering() []uuid.UUID {
	h.mu.Lock()
	defer h.mu.Unlock()
	var runs []uuid.UUID
	for _, entry := range h.byLease {
		if entry.stage == recorded {
			runs = append(runs, entry.runID)
		}
	}
	return runs
}

// cancelled stops those of them whose run has been cancelled.
func (h *holds) cancelled(runs []uuid.UUID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, entry := range h.byLease {
		if entry.stage == recorded && slices.Contains(runs, entry.runID) {
			entry.cancel(fmt.Errorf("%w: the run is %s", ErrLeaseLost, RunCancelled))
		}
	}
}

// stop cancels everything here, and everything added after.
func (h *holds) stop(cause error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.stopped = cause
	for _, entry := range h.byLease {
		entry.cancel(cause)
	}
}

// leases returns the ones still needed.
func (h *holds) leases() []Lease {
	h.mu.Lock()
	defer h.mu.Unlock()
	leases := make([]Lease, 0, len(h.byLease))
	for lease, entry := range h.byLease {
		if entry.stage != recorded {
			leases = append(leases, lease)
		}
	}
	return leases
}
