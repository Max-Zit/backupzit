package archiver

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// 0.72 review R1-5: a file read live (no VSS) is the one the walk saw. A
// folder on its path renamed and replaced by a junction to another user's
// folder (no privilege needed) is caught; only that file fails.
func TestSameAsWalkedJunctionSwap(t *testing.T) {
	root := t.TempDir()
	bob, alice := filepath.Join(root, "bob", "docs"), filepath.Join(root, "alice", "docs")
	for _, d := range []string{bob, alice} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	p := filepath.Join(bob, "a.txt")
	if err := os.WriteFile(p, []byte("bob's"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(alice, "a.txt"), []byte("alice's"), 0o600); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	walked := pinWalked(p, true, fi)
	f, err := openFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := sameAsWalked(f, walked); err != nil {
		t.Errorf("unchanged file: %v", err)
	}
	f.Close()

	// From a VSS snapshot nothing is recorded or checked.
	if pinWalked(p, false, fi) != fi {
		t.Error("a snapshot file was pinned")
	}

	if err := os.Rename(bob, bob+".old"); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", bob, alice).CombinedOutput(); err != nil {
		t.Skipf("no junction: %v %s", err, out)
	}
	f, err = openFile(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := sameAsWalked(f, walked); !errors.Is(err, errChangedWhileRead) {
		t.Errorf("file behind a swapped-in junction read: %v", err)
	}
}
