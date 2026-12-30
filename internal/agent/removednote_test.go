package agent

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/archiver"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// removeHook calls before with each name that is about to be removed.
type removeHook struct {
	backend.Backend
	before func(name string)
}

func (h *removeHook) Remove(ctx context.Context, name string) error {
	h.before(name)
	return h.Backend.Remove(ctx, name)
}

// A backup removed by retention is noted before its space is freed: an
// agent that stops in the middle tells the console with its next run there.
// One that is gone already does not stop the retention.
func TestRemovedBackupsAreReportedAfterAStop(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	repoDir, src := filepath.Join(dir, "repo"), filepath.Join(dir, "src")
	state := filepath.Join(dir, "state", "repo-state.json")
	be, err := backend.OpenLocal(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	noted, freed := true, false
	hook := &removeHook{Backend: be}
	hook.before = func(name string) {
		switch {
		case strings.HasPrefix(name, "snapshots/"+ids[0]):
			_ = os.Remove(filepath.Join(repoDir, "snapshots", ids[0])) // somebody was faster
		case strings.HasPrefix(name, "data/"):
			freed = true
			b, _ := os.ReadFile(state)
			noted = noted && strings.Contains(string(b), ids[0]) && strings.Contains(string(b), ids[1])
		}
	}
	r, err := repo.Init(ctx, hook, repo.Password("noted"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if err := os.WriteFile(filepath.Join(src, "f.txt"), []byte(strings.Repeat(string(rune('a'+i)), 5000)), 0o600); err != nil {
			t.Fatal(err)
		}
		sn, err := archiver.Run(ctx, r, archiver.Options{Paths: []string{src}, Version: "test", Tags: []string{jobTag(5)}})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, sn.ID.String())
	}
	newAgent := func() *Agent {
		return &Agent{log: slog.New(slog.NewTextHandler(io.Discard, nil)), RepoStatePath: state}
	}
	run := api.Run{ID: 7, Kind: api.KindBackup, JobID: 5, Retention: &repo.RetentionPolicy{KeepLast: 1}, KeepSnapshots: ids[2:], Repository: api.Repository{URL: repoDir}}
	if gone, note, warn := newAgent().applyRetention(ctx, r, run); len(gone) != 2 || warn {
		t.Fatalf("retention removed %v: %s", gone, note)
	}
	if !freed || !noted {
		t.Errorf("space freed %v, backups noted before %v", freed, noted)
	}

	// The agent stopped before it reported: a new one knows.
	a := newAgent()
	restore := api.RunResult{}
	a.addRemoved(api.Run{Kind: api.KindRestore, Repository: run.Repository}, &restore)
	other := api.RunResult{}
	a.addRemoved(api.Run{Kind: api.KindBackup, Repository: api.Repository{URL: repoDir + "2"}}, &other)
	if len(restore.Forgotten)+len(other.Forgotten) != 0 {
		t.Errorf("reported with a restore %v or for another repository %v", restore.Forgotten, other.Forgotten)
	}
	var res api.RunResult
	a.addRemoved(run, &res)
	slices.Sort(res.Forgotten)
	want := slices.Sorted(slices.Values(ids[:2]))
	if !slices.Equal(res.Forgotten, want) {
		t.Errorf("next result names %v, want %v", res.Forgotten, want)
	}
	a.removedReported(run, res)
	res = api.RunResult{}
	newAgent().addRemoved(run, &res)
	if len(res.Forgotten) != 0 {
		t.Errorf("reported twice: %v", res.Forgotten)
	}
}
