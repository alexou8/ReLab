package engine

import (
	"context"
	"testing"
	"time"

	"github.com/alexou8/relab/internal/store"
)

// TestABusyItemIsNotWaitedForPastTheBudget: the budget of a renewal is what is
// left until the other leases need it again, and with short leases that is less
// than one full wait.
func TestABusyItemIsNotWaitedForPastTheBudget(t *testing.T) {
	const budget = patience / 4
	var longest time.Duration
	busy, err := eachInTurn(context.Background(), []string{"busy"}, budget,
		func(_ string, wait time.Duration) error {
			longest = max(longest, wait)
			time.Sleep(wait)
			return store.ErrLockTimeout
		})
	if err != nil || len(busy) != 1 {
		t.Errorf("busy %v, error %v", busy, err)
	}
	if longest == 0 || longest > budget {
		t.Errorf("waited %s at a time, want some of the budget of %s", longest, budget)
	}
}
