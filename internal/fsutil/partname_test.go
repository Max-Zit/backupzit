package fsutil

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A new part file removes the ones an interrupted restore left in the
// folder more than partAge ago; younger ones (of a restore that may still
// run) and files of the user stay.
func TestCreatePartRemovesOldParts(t *testing.T) {
	dir := t.TempDir()
	old := partName(time.Now().Add(-partAge - time.Hour))
	keep := []string{partName(time.Now().Add(-time.Hour)), "report.bzpart", ".bz-notes.bzpart", old + ".txt"}
	for _, n := range append([]string{old}, keep...) {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	d, err := OpenFolder(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	f, name, err := d.CreatePart()
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if _, err := os.Lstat(filepath.Join(dir, old)); err == nil {
		t.Error("the old part file is still there")
	}
	for _, n := range append(keep, name) {
		if _, err := os.Lstat(filepath.Join(dir, n)); err != nil {
			t.Error(err)
		}
	}
	if other := PartName(); len(name) > 64 || other == name {
		t.Errorf("part name %q is long or not random", name)
	}
}
