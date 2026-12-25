package docs_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var (
	// link matches the target of a Markdown link or image.
	link = regexp.MustCompile(`\]\(([^)\s]+)\)`)
	// fenced matches a code block, in which brackets are code.
	fenced = regexp.MustCompile("(?s)```.*?```")
	// source matches a link the dashboard makes to a file of this repository.
	source = regexp.MustCompile(`\$\{REPO\}/(?:blob|tree)/main/([^` + "`" + `"#]+)`)
	// atRoot matches a document cited by the bare name it had, or has, in the root.
	atRoot = regexp.MustCompile("`([A-Z][A-Z_]+\\.md)`")
)

// TestEveryLinkInTheDocumentationLeadsSomewhere follows the links between files
// of the repository, in its own documents and in the dashboard. It does not
// follow those to other sites.
func TestEveryLinkInTheDocumentationLeadsSomewhere(t *testing.T) {
	root := repoRoot(t)
	links := 0
	check := func(file, target, path string) {
		links++
		if _, err := os.Stat(path); err != nil {
			t.Errorf("%s links to %s, which is not there", file, target)
		}
	}
	for _, file := range tracked(t, root) {
		path := filepath.Join(root, file)
		switch {
		case strings.HasPrefix(file, ".agents/") || strings.HasPrefix(file, ".claude/"):
			// Vendored, and written for other repositories.
		case strings.HasSuffix(file, ".md"):
			raw := read(t, path)
			for _, m := range link.FindAllStringSubmatch(fenced.ReplaceAllString(raw, ""), -1) {
				target, _, _ := strings.Cut(m[1], "#")
				if target == "" || strings.Contains(target, "://") || strings.HasPrefix(target, "mailto:") {
					continue
				}
				check(file, m[1], filepath.Join(filepath.Dir(path), filepath.FromSlash(target)))
			}
			for _, m := range atRoot.FindAllStringSubmatch(raw, -1) {
				check(file, m[1], filepath.Join(root, m[1]))
			}
		case strings.HasPrefix(file, "web/src/") && (strings.HasSuffix(file, ".ts") || strings.HasSuffix(file, ".tsx")):
			for _, m := range source.FindAllStringSubmatch(read(t, path), -1) {
				check(file, m[1], filepath.Join(root, filepath.FromSlash(m[1])))
			}
		}
	}
	if links < 50 {
		t.Errorf("only %d links were found; the patterns no longer match how they are written", links)
	}
}

// tracked lists the repository's files, or skips where git does not know them,
// as in an unpacked source archive.
func tracked(t *testing.T, root string) []string {
	t.Helper()
	cmd := exec.Command("git", "ls-files") //nolint:noctx // reads an index
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		t.Skipf("list the repository's files: %v", err)
	}
	return strings.Split(strings.TrimSpace(string(out)), "\n")
}

func read(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path) //nolint:gosec // a file of this repository
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
