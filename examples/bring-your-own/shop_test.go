package shop_test

import (
	"os"
	"strings"
	"testing"

	"example.com/shop"

	"github.com/alexou8/relab/relabtest"
	"github.com/alexou8/relab/sdk"
)

// shopDir reaches the handlers through the environment, because they run in
// other processes.
const shopDir = "SHOP_DIR"

func registry() (*sdk.Registry, error) {
	dir := os.Getenv(shopDir)
	if dir == "" {
		dir = os.TempDir() // only to build the registry; nothing runs in it
	}
	s, err := shop.Open(dir)
	if err != nil {
		return nil, err
	}
	return s.Registry()
}

func TestMain(m *testing.M) { relabtest.Main(m, registry) }

func openShop(t *testing.T) shop.Shop {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(shopDir, dir)
	s, err := shop.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// TestOrderSurvivesEveryCrash kills a worker at every crash point of an order,
// and at pairs of them.
func TestOrderSurvivesEveryCrash(t *testing.T) {
	s := openShop(t)
	report := relabtest.Explore(t, "order.yaml", relabtest.Options{MaxRuns: 24, Strict: true})

	// What the shop itself saw, which does not depend on ReLab counting right:
	// one charge and one reservation for every order placed.
	for _, kind := range []string{"charges", "reservations"} {
		n, err := s.Count(kind)
		if err != nil {
			t.Fatal(err)
		}
		if n != report.Runs {
			t.Errorf("the shop has %d %s after %d orders", n, kind, report.Runs)
		}
	}
}

// TestExploringFindsTheBadReservation is about a workflow that is known to be
// broken. A test of your own would not set AllowBroken.
func TestExploringFindsTheBadReservation(t *testing.T) {
	openShop(t)
	report := relabtest.Explore(t, "order-hopeful.yaml", relabtest.Options{
		SkipPairs: true, AllowBroken: true, FailuresDir: t.TempDir(),
	})
	if len(report.Failures) != 1 {
		t.Fatalf("found %d failures, want the one bug there is", len(report.Failures))
	}
	found := report.Failures[0]
	if found.Unstable || len(found.Faults) != 1 || !strings.Contains(found.Violations[0], "already reserved") {
		t.Errorf("found %+v, want one crash after the reservation, every time", found)
	}
	// The scenario it wrote is a regression test: the fixed workflow passes it.
	outcome := relabtest.RunScenario(t, "order.yaml", found.Scenario)
	if outcome.Status != "SUCCEEDED" || outcome.FaultsInjected != 1 {
		t.Errorf("%+v", outcome)
	}
}

// TestOrderSurvivesACrashWhileCharging runs one scenario kept in the project.
func TestOrderSurvivesACrashWhileCharging(t *testing.T) {
	openShop(t)
	relabtest.RunScenario(t, "order.yaml", "testdata/crash-while-charging.yaml")
}
