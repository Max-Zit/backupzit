package restorer_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/restorer"
)

// Up to 0.80 a file was written as "<name>.bzpart" first: one whose name has
// 249 to 255 characters could not be restored, and a file "x.bzpart" of the
// user next to "x" was replaced.
func TestRestoreLongNames(t *testing.T) {
	ctx := context.Background()
	be, err := backend.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	blob, _, err := r.SaveBlob(ctx, repo.DataBlob, []byte("data"))
	if err != nil {
		t.Fatal(err)
	}
	names := []string{strings.Repeat("a", 249), strings.Repeat("b", 255), "x"}
	var tree repo.Tree
	for _, n := range names {
		tree.Nodes = append(tree.Nodes, repo.Node{Name: n, Type: repo.NodeFile, Mode: 0o644, Size: 4, Content: []repo.ID{blob}})
	}
	root, err := r.SaveTree(ctx, &tree)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	target := t.TempDir()
	if err := os.WriteFile(filepath.Join(target, "x.bzpart"), []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := restorer.Run(ctx, r, &repo.Snapshot{Tree: root}, restorer.Options{Target: target})
	if err != nil || len(st.Errors) != 0 {
		t.Fatalf("%v, %q", err, st.Errors)
	}
	for _, n := range names {
		if b, err := os.ReadFile(filepath.Join(target, n)); err != nil || string(b) != "data" {
			t.Errorf("%.10s... (%d): %q, %v", n, len(n), b, err)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(target, "x.bzpart")); string(b) != "mine" {
		t.Errorf("the user's x.bzpart is now %q", b)
	}
	if left, _ := filepath.Glob(filepath.Join(target, ".bz-*")); len(left) != 0 {
		t.Errorf("part files left: %q", left)
	}
}
