package archiver

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/max-zit/backupzit/internal/fsutil"
	"github.com/max-zit/backupzit/internal/repo"
)

// FolderDone gets every folder once its tree is saved, the folders below
// it first, with the tree the snapshot uses (the recover notes, #151).
func TestFolderDone(t *testing.T) {
	src := t.TempDir()
	for _, d := range []string{"a/x", "a/y", "b"} {
		if err := os.MkdirAll(filepath.Join(src, d), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, d, "f.txt"), []byte(d), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	r := testRepo(t)
	var order []string
	trees := map[string]repo.ID{}
	sn, err := Run(ctx, r, Options{Paths: []string{src}, Version: "test", NoParent: true,
		FolderDone: func(p string, id repo.ID) {
			rel, _ := filepath.Rel(src, p)
			order = append(order, filepath.ToSlash(rel))
			trees[filepath.ToSlash(rel)] = id
		}})
	if err != nil {
		t.Fatal(err)
	}
	if len(order) != 5 || order[len(order)-1] != "." {
		t.Fatalf("folders %v", order)
	}
	if slices.Index(order, "a/x") > slices.Index(order, "a") || slices.Index(order, "a/y") > slices.Index(order, "a") {
		t.Errorf("a before its subfolders: %v", order)
	}
	// The tree reported for a is the one the snapshot holds there.
	comps, err := fsutil.SnapshotComponents(filepath.Join(src, "a"))
	if err != nil {
		t.Fatal(err)
	}
	cur, err := r.LoadTree(ctx, sn.Tree)
	if err != nil {
		t.Fatal(err)
	}
	for i, c := range comps {
		n := cur.Find(c)
		if n == nil || n.Subtree == nil {
			t.Fatalf("%s missing in the snapshot", c)
		}
		if i == len(comps)-1 && *n.Subtree != trees["a"] {
			t.Errorf("tree of a %s, reported %s", n.Subtree.Short(), trees["a"].Short())
		}
		if cur, err = r.LoadTree(ctx, *n.Subtree); err != nil {
			t.Fatal(err)
		}
	}
}
