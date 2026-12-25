// Package relabtest crashes your own handlers from `go test`.
//
// It needs three things. A function that builds the registry, called from
// TestMain:
//
//	func registry() (*sdk.Registry, error) {
//		reg := sdk.NewRegistry()
//		reg.MustHandle("charge", charge)
//		return reg, nil
//	}
//
//	func TestMain(m *testing.M) { relabtest.Main(m, registry) }
//
// a workflow definition that names those handlers, and a test:
//
//	func TestOrderSurvivesCrashes(t *testing.T) {
//		relabtest.Explore(t, "order.yaml", relabtest.Options{})
//	}
//
// and RELAB_TEST_DSN, naming a PostgreSQL it may create and drop databases on.
// Tests are skipped without it, so set it in CI.
//
// The crashes are real. Each run has worker processes of its own, which are the
// test binary started again, and a crash ends one with SIGKILL, or with
// TerminateProcess on Windows. No deferred function runs and nothing is flushed.
// A handler therefore shares no memory with the test or with its own earlier
// attempts: what it needs to know has to come from the environment, which
// workers inherit, or from the registry function.
//
// Explore tries every crash point of a clean run and then pairs of them.
// RunScenario runs one scenario file, such as the ones Explore writes for what it
// breaks. Neither proves a workflow correct; docs/explore.md in the ReLab
// repository says what they do not look at.
package relabtest
