package archiver

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
)

// #219: files that are deleted or renamed while a backup walks their folder, as
// on a mail server, are no error; a renamed one is in the backup.
func TestFilesThatDisappear(t *testing.T) {
	old := openSource
	t.Cleanup(func() { openSource = old })
	run := func(t *testing.T, readers int, hook func(dir, name string)) (*repo.Snapshot, []string) {
		r := testRepo(t)
		root := t.TempDir()
		dir := filepath.Join(root, "cur")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, n := range []string{"a", "b", "c", "d"} {
			if err := os.WriteFile(filepath.Join(dir, n), []byte("mail "+n), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		openSource = func(p string) (io.ReadCloser, error) {
			hook(dir, filepath.Base(p))
			return old(p)
		}
		sn, err := Run(context.Background(), r, Options{Paths: []string{root}, NoParent: true, FileReaders: readers})
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		if err := r.WalkTree(context.Background(), sn.Tree, func(_ []string, n *repo.Node) error {
			if n.Type == repo.NodeFile {
				if len(n.Content) == 0 {
					t.Errorf("%s has no content", n.Name)
				}
				names = append(names, n.Name)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return sn, names
	}
	must := func(err error) {
		if err != nil {
			t.Error(err)
		}
	}
	for _, readers := range []int{1, 4} {
		// b is renamed while a is read, or just before b itself is opened.
		for _, at := range []string{"a", "b"} {
			renamed := make(chan struct{})
			var once sync.Once
			sn, names := run(t, readers, func(dir, name string) {
				if name == "b" && at == "a" {
					// Windows renames no file another reader has open.
					<-renamed
				}
				if name == at {
					once.Do(func() {
						defer close(renamed)
						must(os.Rename(filepath.Join(dir, "b"), filepath.Join(dir, "b_S")))
					})
				}
			})
			if !slices.Equal(names, []string{"a", "b_S", "c", "d"}) || len(sn.Stats.Errors) != 0 || sn.Stats.FilesVanished > 1 {
				t.Errorf("%d readers, renamed at %s: %v, errors %q, vanished %d", readers, at, names, sn.Stats.Errors, sn.Stats.FilesVanished)
			}
		}
	}
	did := false
	sn, names := run(t, 1, func(dir, name string) {
		if name == "a" && !did {
			did = true
			must(os.Remove(filepath.Join(dir, "c")))
		}
	})
	if !slices.Equal(names, []string{"a", "b", "d"}) || len(sn.Stats.Errors) != 0 || sn.Stats.FilesVanished != 1 {
		t.Errorf("deleted: %v, errors %q, vanished %d", names, sn.Stats.Errors, sn.Stats.FilesVanished)
	}
	// The whole folder is another one now, as after a disk was unmounted: its
	// files were not deleted, and each is an error as before.
	did = false
	sn, names = run(t, 1, func(dir, name string) {
		if name == "a" && !did {
			did = true
			must(os.Rename(dir, dir+"-away"))
			must(os.Mkdir(dir, 0o755))
		}
	})
	if len(names) > 1 || len(sn.Stats.Errors) < 3 || sn.Stats.FilesVanished != 0 || !strings.Contains(strings.Join(sn.Stats.Errors, " "), "d") {
		t.Errorf("folder gone: %v, errors %q, vanished %d", names, sn.Stats.Errors, sn.Stats.FilesVanished)
	}
}

// A folder that is gone is named as an error, a file is only counted and named
// to the caller.
func TestFolderThatDisappears(t *testing.T) {
	old := openSource
	t.Cleanup(func() { openSource = old })
	root := t.TempDir()
	for _, n := range []string{"a", "b", "sub/x", "sub/y"} {
		p := filepath.Join(root, filepath.FromSlash(n))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(n), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	openSource = func(p string) (io.ReadCloser, error) {
		if filepath.Base(p) == "a" {
			_ = os.Remove(filepath.Join(root, "b"))
			_ = os.RemoveAll(filepath.Join(root, "sub"))
		}
		return old(p)
	}
	var names []string
	sn, err := Run(context.Background(), testRepo(t), Options{Paths: []string{root}, NoParent: true, FileReaders: 1,
		Vanished: func(p string) { names = append(names, filepath.Base(p)) }})
	if err != nil {
		t.Fatal(err)
	}
	if sn.Stats.FilesVanished != 1 || !slices.Equal(names, []string{"b"}) {
		t.Errorf("%d files gone, named %q", sn.Stats.FilesVanished, names)
	}
	if e := sn.Stats.Errors; len(e) != 1 || !strings.HasPrefix(e[0], filepath.Join(root, "sub")+": ") {
		t.Errorf("errors %q", e)
	}
}

// A listed name that can never be opened ends after a few tries, as an error.
func TestNameThatNeverOpens(t *testing.T) {
	old := openSource
	t.Cleanup(func() { openSource = old })
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "x"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	openSource = func(string) (io.ReadCloser, error) { return nil, os.ErrNotExist }
	sn, err := Run(context.Background(), testRepo(t), Options{Paths: []string{dir}, NoParent: true})
	if err != nil || len(sn.Stats.Errors) != 1 || sn.Stats.FilesVanished != 0 {
		t.Errorf("%v %+v", err, sn.Stats)
	}
}
