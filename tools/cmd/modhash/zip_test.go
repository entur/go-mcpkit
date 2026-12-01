package main

import (
	"archive/zip"
	"bytes"
	"testing"

	"golang.org/x/mod/module"
	modzip "golang.org/x/mod/zip"
)

// TestModuleZipShipsTheSkill builds the root module's ZIP from the working
// tree under Go's module-zip rules and requires the add-mcp-package skill
// and the ADR it links to: a symlink or a nested module would drop them.
// Release verification runs the same check on the tagged tree.
func TestModuleZipShipsTheSkill(t *testing.T) {
	m := module.Version{Path: "github.com/entur/go-mcpkit", Version: "v0.0.0-test"}
	var buf bytes.Buffer
	if err := modzip.CreateFromDir(&buf, m, "../../.."); err != nil {
		t.Fatal(err)
	}
	r, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{
		m.String() + "/skills/add-mcp-package/SKILL.md":       false,
		m.String() + "/doc/adr/0004-host-wording.adoc":        false,
		m.String() + "/mcpkittest/catalogtest/catalogtest.go": false,
	}
	for _, f := range r.File {
		if _, ok := want[f.Name]; ok {
			want[f.Name] = f.Mode().IsRegular()
		}
	}
	for name, found := range want {
		if !found {
			t.Errorf("the module ZIP has no regular file %s", name)
		}
	}
}
