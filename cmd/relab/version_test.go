package main

import (
	"runtime/debug"
	"testing"
)

func TestVersionSaysWhereABinaryCameFrom(t *testing.T) {
	module := func(version, sum string) *debug.BuildInfo {
		return &debug.BuildInfo{Main: debug.Module{Path: "github.com/alexou8/relab", Version: version, Sum: sum}}
	}
	for name, tc := range map[string]struct {
		stamped string
		info    *debug.BuildInfo
		want    string
	}{
		"a release binary":           {"v0.1.0", module("(devel)", ""), "v0.1.0"},
		"go install at a version":    {"dev", module("v0.1.0", "h1:x"), "v0.1.0"},
		"go build in a checkout":     {"dev", module("v0.1.1-0.20270101000000-abcdefabcdef+dirty", ""), "dev"},
		"a build without build info": {"dev", nil, "dev"},
	} {
		if got := versionOf(tc.stamped, tc.info); got != tc.want {
			t.Errorf("%s says %q, want %q", name, got, tc.want)
		}
	}
}
