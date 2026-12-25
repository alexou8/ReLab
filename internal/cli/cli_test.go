package cli

import (
	"bytes"
	"testing"
)

func TestVersionIsPrintedOnStandardOutput(t *testing.T) {
	for want, g := range map[string]*global{
		"relab version v0.1.0\n":     {},
		"{\"version\":\"v0.1.0\"}\n": {json: true},
	} {
		var stdout, stderr bytes.Buffer
		cmd := newVersionCmd(g, "v0.1.0")
		cmd.SetOut(&stdout)
		cmd.SetErr(&stderr)
		cmd.SetArgs(nil)
		if err := cmd.Execute(); err != nil || stdout.String() != want || stderr.Len() != 0 {
			t.Errorf("printed %q and %q (%v), want %q", stdout.String(), stderr.String(), err, want)
		}
	}
}
