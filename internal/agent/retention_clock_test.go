package agent

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/archiver"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// 0.71 S1: an agent whose clock is far behind writes a backup that looks
// like the oldest one; the retention of the same run must not remove it.
func TestRetentionKeepsTheBackupJustWritten(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	be, err := backend.OpenLocal(filepath.Join(dir, "repo"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be, repo.Password("retention-clock"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "f.txt"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	var older []string
	for range 2 {
		sn, err := archiver.Run(ctx, r, archiver.Options{Paths: []string{src}, Version: "test", Tags: []string{jobTag(5)}})
		if err != nil {
			t.Fatal(err)
		}
		older = append(older, sn.ID.String())
	}
	tree, err := r.SaveTree(ctx, &repo.Tree{})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	cur := &repo.Snapshot{Time: time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC), Hostname: "pc1", Tags: []string{jobTag(5)}, Tree: tree}
	if _, err := r.SaveSnapshot(ctx, cur); err != nil {
		t.Fatal(err)
	}

	a := &Agent{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	run := api.Run{ID: 1, JobID: 5, Retention: &repo.RetentionPolicy{KeepLast: 1}, Repository: api.Repository{URL: filepath.Join(dir, "repo")}}
	res := a.withRetention(ctx, r, run, api.RunResult{Status: api.StatusSuccess, SnapshotID: cur.ID.String()})
	if slices.Contains(res.Forgotten, cur.ID.String()) {
		t.Fatalf("the backup just written was removed: %v (%s)", res.Forgotten, res.Message)
	}
	if !slices.Contains(res.Forgotten, older[0]) {
		t.Fatalf("forgotten %v, want the oldest real backup among them (%s)", res.Forgotten, res.Message)
	}
	if _, err := r.LoadSnapshot(ctx, cur.ID.String()); err != nil {
		t.Fatalf("the backup just written is gone: %v", err)
	}
}
