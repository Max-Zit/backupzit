package agent

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/archiver"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// #99: a data check reports the snapshots the repository lists (short IDs)
// and that it listed them; a repository that is not there lists none.
func TestRepoCheckListsSnapshots(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	repoDir := filepath.Join(dir, "repo")
	be, err := backend.OpenLocal(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be, repo.Password("check-test"))
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	sn, err := archiver.Run(ctx, r, archiver.Options{Paths: []string{src}, Version: "test", NoParent: true})
	if err != nil {
		t.Fatal(err)
	}
	r.Close()

	a := &Agent{log: slog.New(slog.DiscardHandler), client: &Client{cfg: &Config{}}}
	res := a.repoCheck(ctx, api.Run{Kind: api.KindRepoCheck, Repository: api.Repository{URL: repoDir, Password: "check-test"}})
	if res.Status != api.StatusSuccess || !res.SnapshotsListed || len(res.CheckedSnapshots) != 1 || res.CheckedSnapshots[0] != sn.ID.String()[:api.CheckedSnapshotDigits] {
		t.Fatalf("check: %s %q listed %v %v", res.Status, res.Message, res.SnapshotsListed, res.CheckedSnapshots)
	}
	empty := filepath.Join(dir, "gone")
	if err := os.MkdirAll(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	res = a.repoCheck(ctx, api.Run{Kind: api.KindRepoCheck, Repository: api.Repository{URL: empty, Password: "check-test"}})
	if res.Status != api.StatusFailed || !res.SnapshotsListed || len(res.CheckedSnapshots) != 0 {
		t.Errorf("no repository: %s %q listed %v", res.Status, res.Message, res.SnapshotsListed)
	}
}
