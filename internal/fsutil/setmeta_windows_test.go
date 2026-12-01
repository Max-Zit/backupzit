package fsutil

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// F5: the attributes of a restored file are set only while its name is
// still the file the restore wrote: a hard link to another file put at the
// name in the meantime gets nothing.
func TestSetMetaChecksTheFile(t *testing.T) {
	dir := t.TempDir()
	d, err := OpenFolder(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	idOf := func(name string) FileID {
		f, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		id, ok := IDOf(f)
		if !ok || id == (FileID{}) {
			t.Fatalf("IDOf(%s): %v %v", name, id, ok)
		}
		return id
	}
	attrs := func(name string) uint32 {
		p, _ := windows.UTF16PtrFromString(filepath.Join(dir, name))
		a, err := windows.GetFileAttributes(p)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	os.WriteFile(filepath.Join(dir, "restored.txt"), []byte("ours"), 0o644)
	os.WriteFile(filepath.Join(dir, "secret.txt"), []byte("other"), 0o644)
	ours := idOf("restored.txt")

	// The name still is our file: hidden is set.
	if err := d.SetMeta("restored.txt", windows.FILE_ATTRIBUTE_HIDDEN, true, time.Time{}, ours); err != nil {
		t.Fatal(err)
	}
	if attrs("restored.txt")&windows.FILE_ATTRIBUTE_HIDDEN == 0 {
		t.Error("hidden not set on the restored file")
	}

	// A hard link to another file replaces the name: nothing is changed.
	os.Remove(filepath.Join(dir, "restored.txt"))
	if err := os.Link(filepath.Join(dir, "secret.txt"), filepath.Join(dir, "restored.txt")); err != nil {
		t.Skipf("hard link: %v", err)
	}
	err = d.SetMeta("restored.txt", windows.FILE_ATTRIBUTE_HIDDEN|windows.FILE_ATTRIBUTE_SYSTEM, true, time.Time{}, ours)
	if !errors.Is(err, ErrReplaced) {
		t.Errorf("swapped name: %v, want ErrReplaced", err)
	}
	if a := attrs("secret.txt"); a&(windows.FILE_ATTRIBUTE_HIDDEN|windows.FILE_ATTRIBUTE_SYSTEM) != 0 {
		t.Errorf("the other file got attributes: %#x", a)
	}
	// Without an ID (folders) it works by name as before.
	if err := d.SetMeta("secret.txt", windows.FILE_ATTRIBUTE_ARCHIVE, true, time.Time{}, FileID{}); err != nil {
		t.Error(err)
	}
}
