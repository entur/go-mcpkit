package mcpkit

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// skill is the add-mcp-package skill a host agent reads from the go-mcpkit
// version its build selects (ADR 0004).
const skill = "skills/add-mcp-package/SKILL.md"

// TestSkillShipsInTheModule: the skill is a regular file of the root module,
// so the module ZIP keeps it: no symlink on its path and no nested go.mod
// that would make its directory another module. Its front matter names it,
// and its relative links stay inside the module. tools/cmd/modhash checks
// the ZIP itself.
func TestSkillShipsInTheModule(t *testing.T) {
	for dir := filepath.Dir(skill); dir != "."; dir = filepath.Dir(dir) {
		if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
			t.Errorf("%s is not a plain directory: %v", dir, err)
		}
		if _, err := os.Lstat(filepath.Join(dir, "go.mod")); !os.IsNotExist(err) {
			t.Errorf("%s has a go.mod: the skill would leave the root module", dir)
		}
	}
	fi, err := os.Lstat(skill)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.Mode().IsRegular() {
		t.Fatalf("%s is %v, not a regular file", skill, fi.Mode())
	}
	src, err := os.ReadFile(skill)
	if err != nil {
		t.Fatal(err)
	}
	front, body, ok := strings.Cut(strings.TrimPrefix(string(src), "---\n"), "\n---\n")
	if !bytes.HasPrefix(src, []byte("---\n")) || !ok || !strings.HasPrefix(front, "name: add-mcp-package\ndescription: ") || strings.Count(front, "\n") != 1 {
		t.Errorf("front matter %q", front)
	}
	links := 0
	for rest := body; ; {
		_, after, found := strings.Cut(rest, "](")
		if !found {
			break
		}
		target, _, _ := strings.Cut(after, ")")
		rest = after
		if strings.Contains(target, "://") {
			continue
		}
		links++
		path := filepath.Join(filepath.Dir(skill), target)
		if rel, err := filepath.Rel(".", path); err != nil || strings.HasPrefix(rel, "..") {
			t.Errorf("link %s leaves the module", target)
		} else if fi, err := os.Lstat(path); err != nil || !fi.Mode().IsRegular() {
			t.Errorf("link %s: %v", target, err)
		}
	}
	if links == 0 {
		t.Error("the skill links to no ADR")
	}
}
