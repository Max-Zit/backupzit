package agent

import (
	"bytes"
	"context"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/diskimg"
	"github.com/max-zit/backupzit/internal/repo"
)

// A restore test of a VM whose disks hold no data says so instead of
// "Read and verified 0 random blocks (0 B) of 0" (test round 4, #86).
func TestRestoreTestOfEmptyDisks(t *testing.T) {
	ctx := context.Background()
	repoDir := filepath.Join(t.TempDir(), "repo")
	be, err := backend.OpenLocal(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be, repo.Password("verify-test"))
	if err != nil {
		t.Fatal(err)
	}
	empty := make([]byte, 4*diskimg.BlockSize)
	img, err := diskimg.Store(ctx, r, bytes.NewReader(empty), uint64(len(empty)), 0, "test", "empty.vhdx", nil)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := r.SaveTree(ctx, &repo.Tree{})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	id, err := r.SaveSnapshot(ctx, &repo.Snapshot{Time: time.Now().UTC(), Hostname: "h", Tags: []string{"hyperv"}, Images: []repo.DiskImage{img}, Tree: tree})
	if err != nil {
		t.Fatal(err)
	}
	r.Close()

	a := &Agent{log: slog.New(slog.DiscardHandler)}
	res := a.verifyRun(ctx, api.Run{Kind: api.KindVerify, Repository: api.Repository{URL: repoDir, Password: "verify-test"}, SnapshotID: id.String(), VerifyBlocks: 10})
	if res.Status != api.StatusSuccess || res.Message != "The backed up disks hold no data: nothing to verify" {
		t.Fatalf("restore test of empty disks: %s, %q", res.Status, res.Message)
	}
}
