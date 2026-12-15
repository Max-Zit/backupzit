package restorer

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// #163 for files out of VM and disk-image backups: the files added count
// on the file system of the nearest existing folder above them.
func TestFileSpaceNewFiles(t *testing.T) {
	fakeVolumes(t, 2*gibi, 10*gibi, false)
	target := filepath.Join(t.TempDir(), "restore", "deep")
	f := NewFileSpace()
	f.Add(filepath.Join(target, "etc", "a"), gibi)
	f.Add(filepath.Join(target, "etc", "b"), 1500<<20)
	err := f.Check()
	if !errors.Is(err, ErrNotEnoughSpace) {
		t.Fatalf("err = %v, want ErrNotEnoughSpace", err)
	}
	for _, want := range []string{"V1 has 2.0 GiB free", "needs about 2.6 GiB", "nothing was restored"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("message %q lacks %q", err, want)
		}
	}
	if _, err := os.Stat(filepath.Dir(target)); !os.IsNotExist(err) {
		t.Errorf("the check created a folder: %v", err)
	}
	// A file that fits.
	f = NewFileSpace()
	f.Add(filepath.Join(target, "a"), gibi)
	if err := f.Check(); err != nil {
		t.Fatal(err)
	}
}

// A folder that is another file system counts for that one.
func TestFileSpacePerFileSystem(t *testing.T) {
	fakeVolumes(t, gibi, 10*gibi, false)
	target := t.TempDir()
	if err := os.Mkdir(filepath.Join(target, "vol2"), 0o755); err != nil {
		t.Fatal(err)
	}
	f := NewFileSpace()
	f.Add(filepath.Join(target, "vol2", "x", "big"), 5*gibi)
	if err := f.Check(); err != nil {
		t.Fatalf("on the second file system: %v", err)
	}
	f.Add(filepath.Join(target, "other", "big"), 2*gibi)
	if err := f.Check(); err == nil || !strings.Contains(err.Error(), "V1 has") || strings.Contains(err.Error(), "V2") {
		t.Fatalf("err = %v, want only V1 short", err)
	}
	// A compressing file system is not checked.
	fakeVolumes(t, 0, 0, true)
	f = NewFileSpace()
	f.Add(filepath.Join(target, "big"), 5*gibi)
	if err := f.Check(); err != nil {
		t.Fatal(err)
	}
}

// In place a replaced file counts with its growth, plus the largest one
// once (it is written next to the old one first).
func TestFileSpaceInPlace(t *testing.T) {
	target := t.TempDir()
	old := filepath.Join(target, "old")
	if err := os.WriteFile(old, make([]byte, 10<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	// 70 MiB free: a new 12 MiB file needs 12 + 64 MiB margin, too much;
	// replacing the 10 MiB file needs 2 MiB growth + 10 MiB overlap.
	fakeVolumes(t, 70<<20, 0, false)
	f := NewFileSpace()
	f.Add(filepath.Join(target, "new"), 12<<20)
	if err := f.Check(); !errors.Is(err, ErrNotEnoughSpace) {
		t.Fatalf("new file: %v", err)
	}
	f = NewFileSpace()
	f.Add(old, 12<<20)
	if err := f.Check(); err == nil {
		t.Fatal("replacing: the overlap was not counted")
	}
	fakeVolumes(t, 80<<20, 0, false)
	f = NewFileSpace()
	f.Add(old, 12<<20)
	if err := f.Check(); err != nil {
		t.Fatalf("replacing: %v", err)
	}
	fakeVolumes(t, 70<<20, 0, false)
	f = NewFileSpace()
	f.Add(old, 12<<20)
	err := f.Check()
	if err == nil || !strings.Contains(err.Error(), "count only with what they grow") {
		t.Fatalf("err = %v, want the in-place note", err)
	}
}

// The walk is bounded: past MaxEntries or the deadline Visit stops it and
// the note says only part was counted.
func TestFileSpaceVisitBound(t *testing.T) {
	f := NewFileSpace()
	f.MaxEntries = 2
	for i, want := range []bool{true, true, false, false} {
		if got := f.Visit(); got != want {
			t.Errorf("visit %d = %v, want %v", i, got, want)
		}
	}
	if !f.Partial || !strings.Contains(f.PartialNote(), "first 2 entries") {
		t.Errorf("note %q", f.PartialNote())
	}
	f = NewFileSpace()
	f.Deadline = time.Now().Add(-time.Second)
	if f.Visit() || f.PartialNote() == "" {
		t.Error("deadline not kept")
	}
	if NewFileSpace().PartialNote() != "" {
		t.Error("note without a partial walk")
	}
}

// 0.77 T2: a file selected together with a folder above it is walked twice
// but written once, so it counts once.
func TestFileSpaceSameFileOnce(t *testing.T) {
	fakeVolumes(t, 2*gibi, 10*gibi, false)
	target := filepath.Join(t.TempDir(), "restore")
	f := NewFileSpace()
	for range 3 {
		f.Add(filepath.Join(target, "etc", "big"), 1500<<20)
	}
	if err := f.Check(); err != nil {
		t.Fatalf("one 1.5 GiB file counted more than once: %v", err)
	}
}
