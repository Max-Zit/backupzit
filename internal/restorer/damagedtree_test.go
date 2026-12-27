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

// A folder whose list cannot be read is reported; everything else is restored,
// also with the check for free space that every restore from the console makes.
func TestDamagedFolderListDoesNotStopRestore(t *testing.T) {
	ctx := context.Background()
	be, err := backend.OpenLocal(filepath.Join(t.TempDir(), "repo"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	id, _, err := r.SaveBlob(ctx, repo.DataBlob, []byte("intact"))
	if err != nil {
		t.Fatal(err)
	}
	good, err := r.SaveTree(ctx, &repo.Tree{Nodes: []repo.Node{{Name: "f.txt", Type: repo.NodeFile, Size: 6, Mode: 0o600, Content: []repo.ID{id}}}})
	if err != nil {
		t.Fatal(err)
	}
	lost := repo.ID{7, 7, 7}
	root, err := r.SaveTree(ctx, &repo.Tree{Nodes: []repo.Node{
		{Name: "a", Type: repo.NodeDir, Mode: 0o700, Subtree: &lost},
		{Name: "b", Type: repo.NodeDir, Mode: 0o700, Subtree: &good},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	for _, check := range []bool{false, true} {
		target := t.TempDir()
		st, err := restorer.Run(ctx, r, &repo.Snapshot{Tree: root}, restorer.Options{Target: target, CheckSpace: check})
		if err != nil {
			t.Fatalf("check %v: %v", check, err)
		}
		if len(st.Errors) != 1 || !strings.Contains(st.Errors[0], "cannot be read") {
			t.Errorf("check %v: errors %q", check, st.Errors)
		}
		if b, err := os.ReadFile(filepath.Join(target, "b", "f.txt")); err != nil || string(b) != "intact" {
			t.Errorf("check %v: the intact folder: %q %v", check, b, err)
		}
	}
}
