package archiver

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
)

// #231: files whose content the backup before holds are counted as moved; new
// content is not, also when many new files share it, nor are empty files.
func TestMovedFilesAreCounted(t *testing.T) {
	for _, readers := range []int{1, 4} {
		r := testRepo(t)
		root := t.TempDir()
		write := func(name, content string) {
			p := filepath.Join(root, name)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		run := func(parent *repo.Snapshot) *repo.Snapshot {
			o := Options{Paths: []string{root}, FileReaders: readers, NoParent: parent == nil}
			if parent != nil {
				o.Parent = parent
			}
			sn, err := Run(context.Background(), r, o)
			if err != nil {
				t.Fatal(err)
			}
			return sn
		}
		for i := range 60 {
			write(fmt.Sprintf("old/f%d", i), fmt.Sprint("content ", i))
			write(fmt.Sprintf("old/same%d", i), "the same in all")
		}
		first := run(nil)
		if first.Stats.FilesMoved != 0 || first.Stats.FilesNew != 120 {
			t.Fatalf("first backup: %d new, %d moved", first.Stats.FilesNew, first.Stats.FilesMoved)
		}
		if err := os.Rename(filepath.Join(root, "old"), filepath.Join(root, "sorted")); err != nil {
			t.Fatal(err)
		}
		for i := range 10 {
			write(fmt.Sprintf("new/n%d", i), fmt.Sprint("something new ", i))
			write(fmt.Sprintf("new/note%d", i), "pay us")
			write(fmt.Sprintf("new/empty%d", i), "")
		}
		second := run(first)
		if s := second.Stats; s.FilesNew != 150 || s.FilesMoved != 120 {
			t.Errorf("%d readers: %d new, %d moved, want 150 and 120", readers, s.FilesNew, s.FilesMoved)
		}
	}
}

// Encrypted files are not moved ones when another job of the computer, or a run
// that was cut off, has stored them in the repository before; nor are many
// copies of one file that was there.
func TestEncryptedFilesAreNotMoved(t *testing.T) {
	ctx := context.Background()
	r := testRepo(t)
	root := t.TempDir()
	const n = 120
	name := func(i int, ext string) string { return filepath.Join(root, fmt.Sprintf("f%d%s", i, ext)) }
	for i := range n {
		if err := os.WriteFile(name(i, ""), []byte(fmt.Sprint("document ", i)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	run := func(job string) *repo.Snapshot {
		t.Helper()
		sn, err := Run(ctx, r, Options{Paths: []string{root}, Hostname: "pc", Tags: []string{job}, FileReaders: 2})
		if err != nil {
			t.Fatal(err)
		}
		return sn
	}
	first := run("job:1")
	run("job:2")
	for i := range n {
		if err := os.Remove(name(i, "")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name(i, ".locked"), []byte(fmt.Sprint("encrypted ", i)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if s := run("job:2").Stats; s.FilesNew != n || s.FilesMoved != 0 {
		t.Errorf("first job after the attack: %d new, %d moved", s.FilesNew, s.FilesMoved)
	}
	// Job 1 is compared with its own backup, not with the one job 2 just made.
	sn := run("job:1")
	if sn.Parent == nil || *sn.Parent != first.ID || sn.Stats.FilesNew != n || sn.Stats.FilesMoved != 0 {
		t.Errorf("second job after the attack: parent %v (own %v), %d new, %d moved", sn.Parent, first.ID, sn.Stats.FilesNew, sn.Stats.FilesMoved)
	}
	// All files replaced by copies of one that was there.
	for i := range n {
		if err := os.WriteFile(name(i, ".locked"), []byte("encrypted 0"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(name(i, ".locked"), name(i, ".wiped")); err != nil {
			t.Fatal(err)
		}
	}
	if s := run("job:1").Stats; s.FilesNew != n || s.FilesMoved != 1 {
		t.Errorf("copies of one file: %d new, %d moved, want 1", s.FilesNew, s.FilesMoved)
	}
}
