package archiver

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
)

// A mail that is opened by its owner during the backup moves from new to
// cur: it is in the backup in one of the two.
func TestMailMovedDuringBackup(t *testing.T) {
	old := openSource
	t.Cleanup(func() { openSource = old })
	r := testRepo(t)
	root := t.TempDir()
	for _, d := range []string{"cur", "new", "tmp"} {
		if err := os.Mkdir(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []string{"cur/1:2,S", "cur/2:2,S", "new/8", "new/9"} {
		n = filepath.FromSlash(n)
		if os.PathSeparator == '\\' {
			n = n[:min(len(n), 5)] // no colon in Windows names
		}
		if err := os.WriteFile(filepath.Join(root, n), []byte("mail "+n), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	moved := false
	openSource = func(p string) (io.ReadCloser, error) {
		if !moved { // while the first file is read, whichever it is
			moved = true
			if err := os.Rename(filepath.Join(root, "new", "9"), filepath.Join(root, "cur", "9")); err != nil {
				t.Error(err)
			}
		}
		return old(p)
	}
	sn, err := Run(context.Background(), r, Options{Paths: []string{root}, NoParent: true, FileReaders: 1})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	if err := r.WalkTree(context.Background(), sn.Tree, func(_ []string, n *repo.Node) error {
		if n.Type == repo.NodeFile {
			names = append(names, n.Name)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(names, "9") || !slices.Contains(names, "8") {
		t.Errorf("the moved mail is missing: %v", names)
	}
}
