//go:build windows

package imaging

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func fileAttrs(t *testing.T, p string) uint32 {
	t.Helper()
	name, err := syscall.UTF16PtrFromString(p)
	if err != nil {
		t.Fatal(err)
	}
	a, err := syscall.GetFileAttributes(name) // of a link itself, not followed
	if err != nil {
		t.Fatalf("%s: %v", p, err)
	}
	return a
}

// createKeyed creates p through tg, as a restore does, and returns its key.
func createKeyed(t *testing.T, tg *Target, p string) FileKey {
	t.Helper()
	f, err := tg.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	key := KeyOf(f)
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if key == (FileKey{}) {
		t.Fatalf("%s: no file key", p)
	}
	return key
}

// The attributes of restored NTFS files are set by name, after the file's
// streams (PR #96): only on the entry itself, only on the file the restore
// wrote, and only added.
func TestSetAttrsOnlyOnRestoredEntry(t *testing.T) {
	root, outside := filepath.Clean(t.TempDir()), filepath.Clean(t.TempDir())
	tg := openTarget(t, root)
	dir := filepath.Join(root, "C", "dir")
	if err := tg.Mkdir(dir); err != nil {
		t.Fatal(err)
	}

	a := filepath.Join(dir, "a.txt")
	if err := tg.SetAttrs(a, AttrReadOnly|AttrHidden, createKeyed(t, tg, a)); err != nil {
		t.Fatal(err)
	}
	if got := fileAttrs(t, a) & DOSAttrs; got != AttrReadOnly|AttrHidden {
		t.Errorf("a.txt: attributes %#x", got)
	}

	// A hard link to another file put at the name meanwhile is left alone.
	victim := filepath.Join(outside, "victim.txt")
	if err := os.WriteFile(victim, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	b := filepath.Join(dir, "b.txt")
	key := createKeyed(t, tg, b)
	if err := os.Remove(b); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(victim, b); err != nil {
		t.Skipf("cannot create a hard link: %v", err)
	}
	if err := tg.SetAttrs(b, AttrReadOnly|AttrSystem, key); !errors.Is(err, errReplaced) {
		t.Errorf("hard link: %v, want errReplaced", err)
	}
	if got := fileAttrs(t, victim) & DOSAttrs; got != 0 {
		t.Errorf("victim got attributes %#x", got)
	}

	// Folders: added to those an existing folder has.
	sys := filepath.Join(dir, "sys")
	if err := tg.Mkdir(sys); err != nil {
		t.Fatal(err)
	}
	p, _ := syscall.UTF16PtrFromString(sys)
	if err := syscall.SetFileAttributes(p, syscall.FILE_ATTRIBUTE_SYSTEM); err != nil {
		t.Fatal(err)
	}
	if err := tg.SetAttrs(sys, AttrHidden, FileKey{}); err != nil {
		t.Fatal(err)
	}
	if got := fileAttrs(t, sys) & DOSAttrs; got != AttrHidden|AttrSystem {
		t.Errorf("sys: attributes %#x, want hidden and system", got)
	}

	// A junction put at a folder's name gets them itself, not its target.
	j := filepath.Join(dir, "j")
	folderLink(t, outside, j)
	if err := tg.SetAttrs(j, AttrHidden|AttrSystem, FileKey{}); err != nil {
		t.Fatal(err)
	}
	if got := fileAttrs(t, outside) & DOSAttrs; got != 0 {
		t.Errorf("link target got attributes %#x", got)
	}
	if got := fileAttrs(t, j) & DOSAttrs; got != AttrHidden|AttrSystem {
		t.Errorf("link: attributes %#x", got)
	}
}

// At the original location the entry is opened through its folder too.
func TestSetAttrsOriginalLocation(t *testing.T) {
	dir := filepath.Clean(t.TempDir())
	tg := openTarget(t, "")
	p := filepath.Join(dir, "orig.txt")
	f, err := tg.Create(p)
	if err != nil {
		t.Skipf("original location not usable here: %v", err)
	}
	key := KeyOf(f)
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tg.SetAttrs(p, AttrHidden, key); err != nil {
		t.Fatal(err)
	}
	if got := fileAttrs(t, p) & DOSAttrs; got != AttrHidden {
		t.Errorf("attributes %#x", got)
	}
}
