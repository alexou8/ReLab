package cli

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/alexou8/relab/internal/fault"
)

// The demo ships copies of four files from examples/, so that `relab demo` needs
// nothing but a database. Copies drift. If the corpus's scenario changes and
// the embedded one does not, the demo tells a story the tests no longer prove —
// which is the one failure this project cannot afford, since the demo is the
// argument.
//
// Each scenario differs in exactly one line: its `workflow:` path, because the
// embedded files sit next to each other in a temporary directory rather than in
// examples/. That difference is asserted rather than ignored.
func TestEmbeddedDemoFilesMatchTheCorpus(t *testing.T) {
	for _, c := range []struct {
		embedded string
		original string
		rewrites map[string]string
	}{
		{
			embedded: "demoassets/effectful.yaml",
			original: "../../examples/effectful.yaml",
		},
		{
			embedded: "demoassets/worker-crash-effectful.yaml",
			original: "../../examples/scenarios/worker-crash-effectful.yaml",
			rewrites: map[string]string{
				"workflow: examples/effectful.yaml": "workflow: effectful.yaml",
			},
		},
		{
			embedded: "demoassets/effectful-unprotected.yaml",
			original: "../../examples/effectful-unprotected.yaml",
		},
		{
			embedded: "demoassets/worker-crash-unprotected.yaml",
			original: "../../examples/scenarios/worker-crash-unprotected.yaml",
			rewrites: map[string]string{
				"workflow: examples/effectful-unprotected.yaml": "workflow: effectful-unprotected.yaml",
			},
		},
	} {
		t.Run(filepath.Base(c.embedded), func(t *testing.T) {
			embedded, err := demoAssets.ReadFile(c.embedded)
			if err != nil {
				t.Fatalf("read embedded %s: %v", c.embedded, err)
			}
			original, err := os.ReadFile(c.original)
			if err != nil {
				t.Fatalf("read %s: %v", c.original, err)
			}
			want := string(original)
			for from, to := range c.rewrites {
				if !strings.Contains(want, from) {
					t.Fatalf("%s no longer contains %q, so the rewrite this test allows is stale",
						c.original, from)
				}
				want = strings.ReplaceAll(want, from, to)
			}
			if string(embedded) != want {
				t.Errorf("%s has drifted from %s: `relab demo` would tell a story the "+
					"corpus does not run. Copy the file across (rewriting only the workflow path).",
					c.embedded, c.original)
			}
		})
	}
}

// "Same crash, two outcomes" is only a comparison if one thing changed. This
// holds the two halves to that: the workflows may differ in their name and in
// the charge step's handler, and the scenarios in their name, their workflow and
// which assertion they declare must fail.
func TestTheExperimentChangesOneThing(t *testing.T) {
	protectedDef, err := parseFile("../../examples/effectful.yaml", true)
	if err != nil {
		t.Fatalf("parse the protected workflow: %v", err)
	}
	directDef, err := parseFile("../../examples/effectful-unprotected.yaml", true)
	if err != nil {
		t.Fatalf("parse the unprotected workflow: %v", err)
	}
	for i := range directDef.Steps {
		step := &directDef.Steps[i]
		if step.Name != "charge" {
			continue
		}
		if step.Handler != "charge_direct" || protectedDef.Steps[i].Handler != "charge_once" {
			t.Fatalf("the charge handlers are %q and %q, want charge_once and charge_direct",
				protectedDef.Steps[i].Handler, step.Handler)
		}
		step.Handler = "charge_once"
	}
	if !reflect.DeepEqual(protectedDef.Steps, directDef.Steps) {
		t.Errorf("the two workflows differ in more than how they charge:\n%+v\n%+v",
			protectedDef.Steps, directDef.Steps)
	}

	protected, err := fault.LoadScenario("../../examples/scenarios/worker-crash-effectful.yaml")
	if err != nil {
		t.Fatalf("load the protected scenario: %v", err)
	}
	direct, err := fault.LoadScenario("../../examples/scenarios/worker-crash-unprotected.yaml")
	if err != nil {
		t.Fatalf("load the unprotected scenario: %v", err)
	}
	if protected.Seed != direct.Seed || !reflect.DeepEqual(protected.Faults, direct.Faults) {
		t.Errorf("the two runs are not broken the same way:\n%+v\n%+v", protected.Faults, direct.Faults)
	}
	if !reflect.DeepEqual(protected.Assert, direct.Assert) {
		t.Errorf("the two runs are not held to the same assertions:\n%+v\n%+v",
			protected.Assert, direct.Assert)
	}
	if len(protected.ExpectFailures) != 0 || !slices.Equal(direct.ExpectFailures, []string{"duplicate_effects"}) {
		t.Errorf("expected failures are %v and %v, want none and duplicate_effects",
			protected.ExpectFailures, direct.ExpectFailures)
	}
}
