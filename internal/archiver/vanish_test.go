package archiver_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/max-zit/backupzit/internal/archiver"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// The folder of the backups is gone for a moment right after retention
// removed one: prune must not take that for "no backup left".
func TestPruneWhenAllBackupsVanish(t *testing.T) {
	ctx := context.Background()
	src, dir := t.TempDir(), t.TempDir()
	be, err := backend.Open(ctx, dir, backend.Options{})
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be, repo.Password(""))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var ids []repo.ID
	for _, s := range []string{"one", "two", "three"} {
		if err := os.WriteFile(filepath.Join(src, "f"), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		sn, err := archiver.Run(ctx, r, archiver.Options{Paths: []string{src}})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, sn.ID)
	}
	if err := r.RemoveSnapshot(ctx, ids[0]); err != nil {
		t.Fatal(err)
	}
	sns := filepath.Join(dir, "snapshots")
	if err := os.Rename(sns, sns+".away"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Prune(ctx, repo.PruneOptions{}); err == nil {
		t.Error("pruned although every backup had vanished")
	}
	_ = os.RemoveAll(sns)
	if err := os.Rename(sns+".away", sns); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Prune(ctx, repo.PruneOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids[1:] {
		sn, err := r.LoadSnapshot(ctx, id.String())
		if err != nil {
			t.Fatal(err)
		}
		if err := r.WalkTree(ctx, sn.Tree, func(_ []string, n *repo.Node) error {
			for _, c := range n.Content {
				if _, err := r.LoadBlob(ctx, repo.DataBlob, c); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Error(err)
		}
	}
}
