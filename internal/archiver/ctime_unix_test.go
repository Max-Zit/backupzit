//go:build linux || darwin

package archiver

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

func ctimeOf(t *testing.T, p string) int64 {
	t.Helper()
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	return changeTime(fi)
}

// G2: a file rewritten with the same size and its modification time set
// back (cp -p, rsync -t, a VeraCrypt container) is read again: its change
// time differs. A file left alone is still taken from the previous backup.
func TestChangedFileWithSameMtimeIsReadAgain(t *testing.T) {
	ctx := context.Background()
	r := testRepo(t)
	src := t.TempDir()
	vol := filepath.Join(src, "container.hc")
	still := filepath.Join(src, "still.txt")
	mtime := time.Date(2024, 3, 1, 10, 0, 0, 0, time.UTC)
	for _, p := range []string{vol, still} {
		if err := os.WriteFile(p, []byte("AAAAAAAA"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	first, err := Run(ctx, r, Options{Paths: []string{src}})
	if err != nil {
		t.Fatal(err)
	}
	c0 := ctimeOf(t, vol)
	if c0 == 0 {
		t.Skip("the file system reports no change time")
	}
	// The change time has the clock's resolution: write until it moves.
	for i := 0; ctimeOf(t, vol) == c0; i++ {
		if i == 1000 {
			t.Fatal("the change time does not move")
		}
		if i > 0 {
			time.Sleep(5 * time.Millisecond)
		}
		if err := os.WriteFile(vol, []byte("BBBBBBBB"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(vol, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	second, err := Run(ctx, r, Options{Paths: []string{src}, Parent: first})
	if err != nil {
		t.Fatal(err)
	}
	if second.Stats.FilesChanged != 1 || second.Stats.FilesSkipped != 1 {
		t.Fatalf("changed %d, unchanged %d; want 1 and 1", second.Stats.FilesChanged, second.Stats.FilesSkipped)
	}
	tree, err := r.LoadTree(ctx, second.Tree)
	if err != nil {
		t.Fatal(err)
	}
	n := findNode(t, ctx, r, tree, vol)
	if n.CTime == 0 || n.Size != 8 {
		t.Fatalf("node %+v", n)
	}
	// A third backup with nothing changed reads nothing and writes the same
	// tree for the folder: the change time does not move by itself, so the
	// trees of unchanged folders are still shared between backups.
	third, err := Run(ctx, r, Options{Paths: []string{src}, Parent: second})
	if err != nil {
		t.Fatal(err)
	}
	tree3, err := r.LoadTree(ctx, third.Tree)
	if err != nil {
		t.Fatal(err)
	}
	if s2, s3 := findNode(t, ctx, r, tree, src), findNode(t, ctx, r, tree3, src); third.Stats.FilesSkipped != 2 || *s2.Subtree != *s3.Subtree {
		t.Fatalf("unchanged run: skipped %d, folder tree %v -> %v", third.Stats.FilesSkipped, *s2.Subtree, *s3.Subtree)
	}
}

// findNode walks the snapshot tree down to the node of p.
func findNode(t *testing.T, ctx context.Context, r *repo.Repository, tree *repo.Tree, p string) repo.Node {
	t.Helper()
	parts := splitPath(p)
	for i, name := range parts {
		n := tree.Find(name)
		if n == nil {
			t.Fatalf("%s: %s not in the tree", p, name)
		}
		if i == len(parts)-1 {
			return *n
		}
		var err error
		if tree, err = r.LoadTree(ctx, *n.Subtree); err != nil {
			t.Fatal(err)
		}
	}
	t.Fatalf("%s not found", p)
	return repo.Node{}
}

func splitPath(p string) []string {
	var out []string
	for d := p; d != "/" && d != "."; d = filepath.Dir(d) {
		out = append([]string{filepath.Base(d)}, out...)
	}
	return out
}

// X10: a file with more than one hard link is compared by size and
// modification time only: another link (a rotation of rsnapshot, Dirvish
// or BackupPC) changes its change time, and it must not be read again.
func TestHardLinkedFileIgnoresChangeTime(t *testing.T) {
	ctx := context.Background()
	r := testRepo(t)
	src, links := t.TempDir(), t.TempDir()
	f := filepath.Join(src, "rotated.dat")
	if err := os.WriteFile(f, []byte("daily.0"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(f, filepath.Join(links, "daily.1")); err != nil {
		t.Skip("no hard links here:", err)
	}
	first, err := Run(ctx, r, Options{Paths: []string{src}})
	if err != nil {
		t.Fatal(err)
	}
	if c := ctimeOf(t, f); c != 0 {
		t.Fatalf("change time %d of a hard-linked file, want 0 (not known)", c)
	}
	// Another link changes the change time of the file (later than the
	// clock's resolution).
	time.Sleep(50 * time.Millisecond)
	if err := os.Link(f, filepath.Join(links, "daily.2")); err != nil {
		t.Fatal(err)
	}
	second, err := Run(ctx, r, Options{Paths: []string{src}, Parent: first})
	if err != nil {
		t.Fatal(err)
	}
	if second.Stats.FilesSkipped != 1 || second.Stats.FilesChanged != 0 {
		t.Fatalf("hard-linked file: changed %d, unchanged %d; want 0 and 1", second.Stats.FilesChanged, second.Stats.FilesSkipped)
	}
	tree, err := r.LoadTree(ctx, second.Tree)
	if err != nil {
		t.Fatal(err)
	}
	if n := findNode(t, ctx, r, tree, f); n.CTime != 0 {
		t.Fatalf("change time recorded for a hard-linked file: %d", n.CTime)
	}
}
