package testsupport

import (
	"strings"
	"testing"
)

// Each package's tests run in their own process, so a name is only safe if it
// cannot be derived from anything two processes share. The clock is shared.
func TestDatabaseNamesShareNothingBetweenProcesses(t *testing.T) {
	const names = 1000
	seen := make(map[string]bool, names)
	for range names {
		name := databaseName()
		if seen[name] {
			t.Fatalf("%s was handed out twice", name)
		}
		seen[name] = true
		if len(name) > 63 {
			t.Fatalf("%s is longer than a PostgreSQL identifier: it would be truncated, and the "+
				"part that makes it unique is at the end", name)
		}
		// The random part has to be a whole random UUID. A counter or a
		// timestamp in its place is what collided.
		if id := strings.TrimPrefix(name, "relab_test_"); len(id) != 32 || id[12] != '4' {
			t.Fatalf("%s does not end in a version 4 UUID", name)
		}
	}
}
