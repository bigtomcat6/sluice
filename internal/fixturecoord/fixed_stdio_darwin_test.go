//go:build darwin

package fixturecoord

import (
	"os"
	"path/filepath"
	"testing"
)

// Real retained private files only; no process or public libproc boundary.
func TestIncrement4FixedStdio(t *testing.T) {
	root, err := os.MkdirTemp(os.TempDir(), "mrt12-fixed-objects-")
	if err != nil {
		t.Fatal(err)
	}
	in, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.OpenFile(filepath.Join(root, "output"), os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	stdio, err := BindFixedStdio(in, out, out)
	if err != nil {
		t.Fatal(err)
	}
	objects, mappings, provenance, err := stdio.facts()
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != 2 || len(mappings) != 3 || len(provenance) != 3 || mappings[1].ObjectID != "output" || mappings[2].ObjectID != "output" {
		t.Fatal("actual retained alias lost")
	}
	if objects[0].Kind != "null" || objects[0].Access != "read" || objects[1].Access != "write" || !objects[1].Append {
		t.Fatal("actual descriptor modes lost")
	}
	if _, err = out.WriteString("mutable output growth"); err != nil {
		t.Fatal(err)
	}
	after, _, _, err := stdio.facts()
	if err != nil || after[1] != objects[1] {
		t.Fatal("mutable size/content became object identity")
	}
	if _, err = BindFixedStdio(nil, out, out); err == nil {
		t.Fatal("nil object admitted")
	}
	other, err := os.OpenFile(filepath.Join(root, "output"), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	different, err := BindFixedStdio(in, out, other)
	if err != nil {
		t.Fatal(err)
	}
	separate, _, _, err := different.facts()
	if err != nil || len(separate) != 3 || separate[2].ID != "stderr" {
		t.Fatal("equal vnode invented exact object alias")
	}
	if err = other.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err = different.facts(); err == nil {
		t.Fatal("closed original admitted")
	}
}
