package agent

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/archiver"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/fsutil"
	"github.com/max-zit/backupzit/internal/repo"
)

// newRecoverLab is the autoprune lab whose failed backup (run 6) wrote a
// recover note naming its source folder, as backupPaths does.
func newRecoverLab(t *testing.T) *autoPruneLab {
	t.Helper()
	ctx := context.Background()
	l := &autoPruneLab{dir: t.TempDir()}
	l.repoDir = filepath.Join(l.dir, "repo")
	l.src = filepath.Join(l.dir, "src")
	var err error
	if l.be, err = backend.OpenLocal(l.repoDir); err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, l.be, repo.Password("auto-prune"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(l.src, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	l.write(t, "good.bin")
	if _, err := archiver.Run(ctx, r, archiver.Options{Paths: []string{l.src}, Version: "test", Tags: []string{jobTag(5)}}); err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	l.a = &Agent{log: slog.New(slog.NewTextHandler(io.Discard, nil)), RepoStatePath: filepath.Join(l.dir, "state", "repo-state.json"), version: "test"}
	l.run = api.Run{ID: 7, Kind: api.KindBackup, JobID: 5, AutoPrune: true, Repository: api.Repository{URL: l.repoDir, Password: "auto-prune"}}

	l.write(t, filepath.Join("docs", "lost.bin"))
	fr, err := repo.Open(ctx, noIndex{l.be}, repo.Password("auto-prune"))
	if err != nil {
		t.Fatal(err)
	}
	failedRun := l.run
	failedRun.ID = 6
	l.a.repoStarted(failedRun)
	notes := l.a.startRecoverNotes(fr, failedRun, []string{l.src})
	_, err = archiver.Run(ctx, fr, archiver.Options{Paths: []string{l.src}, Version: "test", Tags: []string{jobTag(5)}, FolderDone: notes.folderDone})
	if err == nil {
		t.Fatal("setup: the backup was meant to fail on the index")
	}
	res := failed(err)
	notes.finish(ctx, &res, false)
	var d api.RecoverableDetails
	if json.Unmarshal(res.Details, &d) != nil || d.NotedFolders != 1 {
		t.Fatalf("details of the failed backup %s", res.Details)
	}
	_ = fr.Close()
	l.a.repoFinished(failedRun, api.StatusFailed)
	return l
}

// The automatic prune after the next good backup keeps what the failed
// one noted and waits until the hold ends.
func TestAutoPruneKeepsRecoverable(t *testing.T) {
	ctx := context.Background()
	l := newRecoverLab(t)
	before := l.packs(t)
	note, failed := l.a.autoPrune(ctx, l.open(t), l.run, false)
	if failed || strings.Contains(note, "freed") {
		t.Fatalf("note %q, failed %v", note, failed)
	}
	if after := l.packs(t); after != before {
		t.Errorf("packs: %d before, %d after", before, after)
	}
	l.a.repoMu.Lock()
	m := *l.a.markLocked(l.repoDir)
	l.a.repoMu.Unlock()
	if m.FailedAt.IsZero() || time.Until(m.HeldUntil) < repo.RecoverGrace-time.Hour {
		t.Fatalf("mark %+v: the failure must stay pending until the hold ends", m)
	}
}

// The recover run adds the noted folder under its real path as a restore
// point of the job; the note goes. Dismissing removes the note.
func TestRecoverRun(t *testing.T) {
	ctx := context.Background()
	l := newRecoverLab(t)
	run := api.Run{ID: 9, Kind: api.KindRecover, JobID: 5, RecoverRun: 6, Repository: l.run.Repository}
	res := l.a.recoverRun(ctx, run)
	if res.Status != api.StatusSuccess || res.SnapshotID == "" {
		t.Fatalf("result %+v", res)
	}
	var d api.RecoverDetails
	if err := json.Unmarshal(res.Details, &d); err != nil || len(d.Folders) != 1 {
		t.Fatalf("details %s", res.Details)
	}
	if abs, _ := filepath.Abs(l.src); !strings.EqualFold(filepath.Clean(d.Folders[0].Path), abs) || d.Folders[0].Files != 2 {
		t.Errorf("folder %+v, want %s with 2 files", d.Folders[0], abs)
	}
	r := l.open(t)
	sn, err := r.LoadSnapshot(ctx, res.SnapshotID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(sn.Tags, jobTag(5)) || !slices.Contains(sn.Tags, "recovered") || len(sn.Paths) != 1 {
		t.Errorf("snapshot tags %v paths %v", sn.Tags, sn.Paths)
	}
	// The run had finished every folder: the restore point has them where
	// its backup would (the source under its full path).
	comps, err := fsutil.SnapshotComponents(filepath.Join(l.src, "docs"))
	if err != nil {
		t.Fatal(err)
	}
	cur, err := r.LoadTree(ctx, sn.Tree)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range comps {
		n := cur.Find(c)
		if n == nil || n.Subtree == nil {
			t.Fatalf("%s missing in the restore point (want %v)", c, comps)
		}
		if cur, err = r.LoadTree(ctx, *n.Subtree); err != nil {
			t.Fatal(err)
		}
	}
	if cur.Find("lost.bin") == nil {
		t.Errorf("docs holds %+v", cur.Nodes)
	}
	if ns, _, _ := r.RecoverNotes(ctx); len(ns) != 0 {
		t.Errorf("notes left after the recovery: %d", len(ns))
	}
	// Once more: nothing left to recover.
	if again := l.a.recoverRun(ctx, run); again.Status != api.StatusFailed || !strings.Contains(again.Message, "no finished folders") {
		t.Errorf("second recovery %+v", again)
	}

	l2 := newRecoverLab(t)
	dis := l2.a.recoverRun(ctx, api.Run{ID: 10, Kind: api.KindRecover, JobID: 5, RecoverRun: 6, RecoverDismiss: true, Repository: l2.run.Repository})
	if dis.Status != api.StatusSuccess || !strings.Contains(dis.Message, "1 recover note removed") {
		t.Fatalf("dismiss %+v", dis)
	}
	if ns, _, _ := l2.open(t).RecoverNotes(ctx); len(ns) != 0 {
		t.Errorf("notes left after dismissing: %d", len(ns))
	}
}
