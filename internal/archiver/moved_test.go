package archiver

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
)

// #231: files whose content an earlier backup holds are counted as moved; new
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
		for i := range 30 {
			write(fmt.Sprintf("old/f%d", i), fmt.Sprint("content ", i))
			write(fmt.Sprintf("old/same%d", i), "the same in all")
		}
		first := run(nil)
		if first.Stats.FilesMoved != 0 || first.Stats.FilesNew != 60 {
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
		if s := second.Stats; s.FilesNew != 90 || s.FilesMoved != 60 {
			t.Errorf("%d readers: %d new, %d moved, want 90 and 60", readers, s.FilesNew, s.FilesMoved)
		}
	}
}
