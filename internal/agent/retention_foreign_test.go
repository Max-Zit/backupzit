package agent

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/archiver"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// G3: backups an earlier console made in the folder (imported into this
// console) carry its tag job:5; a new job here with ID 5 must neither
// remove them with its retention nor build on them, nor copy them.
func TestForeignSnapshotsAreNotTheJobsOwn(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	be, err := backend.OpenLocal(filepath.Join(dir, "repo"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be, repo.Password("foreign"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	backup := func(content string, skip func(*repo.Snapshot) bool) *repo.Snapshot {
		t.Helper()
		if err := os.WriteFile(filepath.Join(src, "f.txt"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		sn, err := archiver.Run(ctx, r, archiver.Options{Paths: []string{src}, Version: "test", Hostname: "pc1", Tags: []string{jobTag(5)},
			SkipParent: skip})
		if err != nil {
			t.Fatal(err)
		}
		return sn
	}
	old1, old2 := backup("old 1", nil).ID.String(), backup("old 2", nil).ID.String() // the earlier console's job 5
	foreign := []string{old1, old2}
	run := api.Run{ID: 1, JobID: 5, Retention: &repo.RetentionPolicy{KeepLast: 1}, ForeignSnapshots: foreign, Repository: api.Repository{URL: filepath.Join(dir, "repo")}}

	if last, err := lastJobSnapshot(ctx, r, run); err != nil || last != nil {
		t.Fatalf("Microsoft 365 parent %v (%v), want none", last, err)
	}

	// The new job's first backup does not build on them, its second on the first.
	first := backup("new 1", foreignFilter(run))
	if first.Parent != nil {
		t.Fatalf("the first backup of the new job has the imported parent %v", first.Parent)
	}
	second := backup("new 2", foreignFilter(run))
	if second.Parent == nil || *second.Parent != first.ID {
		t.Fatalf("parent of the second backup %v, want %v", second.Parent, first.ID)
	}
	new1, new2 := first.ID.String(), second.ID.String()
	a := &Agent{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	res := a.withRetention(ctx, r, run, api.RunResult{Status: api.StatusSuccess, SnapshotID: new2})
	if !slices.Equal(res.Forgotten, []string{new1}) {
		t.Fatalf("forgotten %v, want only the job's own older backup %s (%s)", res.Forgotten, new1, res.Message)
	}
	for _, id := range foreign {
		if _, err := r.LoadSnapshot(ctx, id); err != nil {
			t.Fatalf("imported backup %s removed: %v", id, err)
		}
	}
	if own := ownFilter(run); own(&repo.Snapshot{ID: mustID(t, old1), Tags: []string{jobTag(5)}}) {
		t.Fatal("an imported backup counts as the job's own")
	}

	// An older console names none: as before, every backup with the tag is
	// the job's (the old ones go).
	old := run
	old.ForeignSnapshots = nil
	res = a.withRetention(ctx, r, old, api.RunResult{Status: api.StatusSuccess, SnapshotID: new2})
	if len(res.Forgotten) != 2 || !slices.Contains(res.Forgotten, old1) || !slices.Contains(res.Forgotten, old2) {
		t.Fatalf("without the list: forgotten %v (%s)", res.Forgotten, res.Message)
	}
}

func mustID(t *testing.T, s string) repo.ID {
	t.Helper()
	id, err := repo.ParseID(s)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// X8: the end of a SQL Server log chain (and the MySQL binary log state)
// is read from the job's own backups only, never from imported ones with
// the same tag.
func TestJobSnapshotsSkipImported(t *testing.T) {
	id := func(b byte) repo.ID { var x repo.ID; x[0] = b; return x }
	own := &repo.Snapshot{ID: id(1), Tags: []string{"job:5"}}
	imported := &repo.Snapshot{ID: id(2), Tags: []string{"job:5"}}
	other := &repo.Snapshot{ID: id(3), Tags: []string{"job:6"}}
	run := api.Run{JobID: 5, ForeignSnapshots: []string{imported.ID.String()}}
	if got := jobSnapshots([]*repo.Snapshot{own, imported, other}, run); !slices.Equal(got, []*repo.Snapshot{own}) {
		t.Fatalf("jobSnapshots = %v, want only the job's own", got)
	}
}
