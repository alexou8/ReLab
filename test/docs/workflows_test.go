package docs_test

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// TestActionsArePinned: a tag in somebody else's repository can be moved, and the
// workflows publish releases. The comment is what Dependabot and a reader go by.
func TestActionsArePinned(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(repoRoot(t), ".github", "workflows", "*.yml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("found no workflows: %v", err)
	}
	uses := regexp.MustCompile(`(?m)^\s*(?:- )?uses:\s*(.+?)\s*$`)
	pinned := regexp.MustCompile(`^[\w.-]+/[\w./-]+@[0-9a-f]{40} # v\d+(\.\d+)*$`)
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		found := uses.FindAllStringSubmatch(string(raw), -1)
		if len(found) == 0 {
			t.Errorf("%s uses no action, or this test cannot read it", filepath.Base(file))
		}
		for _, use := range found {
			if !pinned.MatchString(use[1]) {
				t.Errorf("%s: %q is not pinned to a commit with its version beside it", filepath.Base(file), use[1])
			}
		}
	}
}
