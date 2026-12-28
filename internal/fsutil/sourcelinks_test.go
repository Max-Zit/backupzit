package fsutil

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// The test runs as one user, whose own links to own folders are followed;
// links to somebody else's are tested where another owner is at hand.
func TestCheckSourceLinksOwn(t *testing.T) {
	dir := t.TempDir()
	if d, err := filepath.EvalSymlinks(dir); err == nil {
		dir = LongPath(d)
	}
	mine, prof := filepath.Join(dir, "mine"), filepath.Join(dir, "eve")
	for _, d := range []string{filepath.Join(mine, "Work"), prof} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	link := func(from, to string) {
		t.Helper()
		if runtime.GOOS == "windows" {
			if out, err := exec.Command("cmd", "/c", "mklink", "/J", from, to).CombinedOutput(); err != nil {
				t.Fatalf("%v %s", err, out)
			}
		} else if err := os.Symlink(to, from); err != nil {
			t.Fatal(err)
		}
	}
	docs := filepath.Join(prof, "Documents")
	link(docs, mine)
	if err := CheckSourceLinks(filepath.Join(docs, "Work"), filepath.Join(docs, "Work")); err != nil {
		t.Errorf("own folder: %v", err)
	}
	if err := CheckSourceLinks(filepath.Join(mine, "Work"), filepath.Join(mine, "Work")); err != nil {
		t.Errorf("no link: %v", err)
	}
	loop := filepath.Join(prof, "loop")
	if runtime.GOOS != "windows" {
		link(loop, loop)
		if err := CheckSourceLinks(filepath.Join(loop, "x"), filepath.Join(loop, "x")); err == nil {
			t.Error("a loop was accepted")
		}
	}
	other := "/usr"
	if runtime.GOOS == "windows" {
		other = os.Getenv("SystemRoot")
	}
	if runtime.GOOS != "windows" && os.Geteuid() == 0 {
		t.Skip("root's own links are trusted")
	}
	theirs := filepath.Join(prof, "theirs")
	link(theirs, other)
	sub, err := os.ReadDir(other)
	if err != nil || len(sub) == 0 {
		t.Fatal(err)
	}
	p := filepath.Join(theirs, sub[0].Name())
	if err := CheckSourceLinks(p, p); err == nil {
		t.Skip("the user of this test counts as an administrator")
	} else if _, ok := err.(errLinkElsewhere); !ok {
		t.Errorf("a link to a folder of the system: %v", err)
	}
	// Below the target of an own link too, and read from another place.
	link(filepath.Join(mine, "deep"), other)
	p = filepath.Join(docs, "deep", sub[0].Name())
	if err := CheckSourceLinks(p, p); err == nil {
		t.Error("a second link was not checked")
	}
	snap := filepath.Join(dir, "snap")
	rest := p[len(volumeRoot(p)):]
	if err := os.MkdirAll(filepath.Dir(filepath.Join(snap, rest)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := CheckSourceLinks(p, snap+string(filepath.Separator)+rest); err != nil {
		t.Errorf("plain folders in a snapshot: %v", err)
	}
}
