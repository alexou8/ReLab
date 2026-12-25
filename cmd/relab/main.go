// Command relab is the single ReLab binary. It runs the control plane
// (`relab server`), a worker (`relab worker`), and the operator verbs that
// register workflows, start runs, inspect history, replay it and assert on it.
//
// One binary rather than several keeps deployment to one artifact and
// guarantees that the server and the workers in a deployment agree on the event
// schema — a mismatch there is exactly the kind of failure this project exists
// to catch, and it should be caught in tests, not in production.
package main

import (
	"errors"
	"fmt"
	"os"
	"runtime/debug"

	"github.com/alexou8/relab/internal/cli"
)

// version is set at build time with -ldflags. It is reported by `relab version`
// and recorded on every worker row, so a run's history says which build
// produced it.
var version = "dev"

// versionOf returns the version to report. `go install` at a version passes no
// -ldflags, but the module it installed says which one it is. A build from a
// checkout has no checksum there and stays "dev", whatever tag is nearby.
func versionOf(stamped string, info *debug.BuildInfo) string {
	if stamped == "dev" && info != nil && info.Main.Sum != "" {
		return info.Main.Version
	}
	return stamped
}

func main() {
	info, _ := debug.ReadBuildInfo()
	if err := cli.Execute(versionOf(version, info)); err != nil {
		var exit cli.ExitError
		if errors.As(err, &exit) {
			os.Exit(exit.Code)
		}
		// cobra has already printed usage errors; anything else is reported
		// here, once, on stderr. The error is not logged as well — an error is
		// either handled or returned, never both.
		if !errors.Is(err, cli.ErrAlreadyReported) {
			fmt.Fprintln(os.Stderr, "relab:", err)
		}
		os.Exit(1)
	}
}
