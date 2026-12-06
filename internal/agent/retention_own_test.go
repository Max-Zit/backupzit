package agent

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/archiver"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// A host whose clock was set back stamps its new backup older than the
// others. Retention sorts by that time, so keep-last would remove the backup
// the run has just made. A run never removes its own backups.
func TestRetentionNeverRemovesTheRunsOwnSnapshot(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	be, err := backend.OpenLocal(filepath.Join(dir, "repo"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be, repo.Password("retention-own"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "f.txt"), []byte(strings.Repeat("x", 1000)), 0o644); err != nil {
		t.Fatal(err)
	}
	older, err := archiver.Run(ctx, r, archiver.Options{Paths: []string{src}, Version: "test", Tags: []string{"run:1", jobTag(5)}})
	if err != nil {
		t.Fatal(err)
	}
	// The run's own snapshot, dated two days back by a wrong clock.
	own := &repo.Snapshot{Time: time.Now().Add(-48 * time.Hour), Tree: older.Tree, Tags: []string{"run:2", jobTag(5)}}
	ownID, err := r.SaveSnapshot(ctx, own)
	if err != nil {
		t.Fatal(err)
	}

	a := &Agent{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	run := api.Run{ID: 2, JobID: 5, Retention: &repo.RetentionPolicy{KeepLast: 1}, Repository: api.Repository{URL: filepath.Join(dir, "repo")}}
	forgotten, note, _ := a.applyRetention(ctx, r, run)
	for _, id := range forgotten {
		if id == ownID.String() {
			t.Fatalf("retention removed the run's own snapshot (note %q)", note)
		}
	}
	if _, err := r.LoadSnapshot(ctx, ownID.String()); err != nil {
		t.Fatalf("the run's own snapshot is gone: %v", err)
	}
}
