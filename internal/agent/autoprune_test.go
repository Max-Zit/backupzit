package agent

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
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
	"github.com/max-zit/backupzit/internal/checker"
	"github.com/max-zit/backupzit/internal/repo"
)

// noIndex refuses index files: a backup that uploaded its packs and then
// failed (a full storage, a lost connection) before its index was written.
type noIndex struct{ backend.Backend }

func (n noIndex) Save(ctx context.Context, name string, data []byte) error {
	if strings.HasPrefix(name, "index/") {
		return errors.New("disk full")
	}
	return n.Backend.Save(ctx, name, data)
}

type autoPruneLab struct {
	dir, repoDir, src string
	be                *backend.Local
	a                 *Agent
	run               api.Run
}

// newAutoPruneLab makes a repository with one good backup and the packs a
// failed backup left, and an agent that recorded the failure.
func newAutoPruneLab(t *testing.T) *autoPruneLab {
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
	if err := os.MkdirAll(l.src, 0o755); err != nil {
		t.Fatal(err)
	}
	l.write(t, "good.bin")
	if _, err := archiver.Run(ctx, r, archiver.Options{Paths: []string{l.src}, Version: "test", Tags: []string{jobTag(5)}}); err != nil {
		t.Fatal(err)
	}
	_ = r.Close()

	l.a = &Agent{log: slog.New(slog.NewTextHandler(io.Discard, nil)), RepoStatePath: filepath.Join(l.dir, "state", "repo-state.json")}
	l.run = api.Run{ID: 7, Kind: api.KindBackup, JobID: 5, AutoPrune: true, Repository: api.Repository{URL: l.repoDir}}

	// The failed backup: new data whose packs reach the storage, no index.
	l.write(t, "lost.bin")
	fr, err := repo.Open(ctx, noIndex{l.be}, repo.Password("auto-prune"))
	if err != nil {
		t.Fatal(err)
	}
	failedRun := l.run
	failedRun.ID = 6
	l.a.repoStarted(failedRun)
	if _, err := archiver.Run(ctx, fr, archiver.Options{Paths: []string{l.src}, Version: "test", Tags: []string{jobTag(5)}}); err == nil {
		t.Fatal("setup: the backup was meant to fail on the index")
	}
	_ = fr.Close()
	l.a.repoFinished(failedRun, api.StatusFailed)
	return l
}

func (l *autoPruneLab) write(t *testing.T, name string) {
	t.Helper()
	b := make([]byte, 3<<20)
	_, _ = rand.Read(b)
	if err := os.WriteFile(filepath.Join(l.src, name), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (l *autoPruneLab) open(t *testing.T) *repo.Repository {
	t.Helper()
	r, err := repo.Open(context.Background(), l.be, repo.Password("auto-prune"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

func (l *autoPruneLab) packs(t *testing.T) int {
	t.Helper()
	names, err := l.be.List(context.Background(), "data")
	if err != nil {
		t.Fatal(err)
	}
	return len(names)
}

// The successful backup after a failed one frees the packs that one left,
// keeps every block a backup uses, and forgets the failure.
func TestAutoPruneAfterFailedBackup(t *testing.T) {
	ctx := context.Background()
	l := newAutoPruneLab(t)
	r := l.open(t)
	before := l.packs(t)
	note, failed := l.a.autoPrune(ctx, r, l.run, false)
	if failed || !strings.Contains(note, "freed the space no backup uses after an earlier failed backup") {
		t.Fatalf("note %q, failed %v", note, failed)
	}
	if after := l.packs(t); after >= before {
		t.Errorf("packs: %d before, %d after", before, after)
	}
	res, err := checker.Run(ctx, l.open(t), checker.Options{ReadData: true})
	if err != nil || len(res.Errors) > 0 {
		t.Fatalf("check after the automatic prune: %v %v", err, res.Errors)
	}
	// Done: the next backup prunes no more (a fresh agent reads the file).
	b := &Agent{log: l.a.log, RepoStatePath: l.a.RepoStatePath}
	b.marks = repoMarks{}
	if note, _ := b.autoPrune(ctx, l.open(t), l.run, false); strings.Contains(note, "freed") {
		t.Errorf("pruned again: %q", note)
	}
}

// keepsVersions stands for an S3 bucket with Object Lock that keeps the
// versions of what is removed: each remove only hides the object.
type keepsVersions struct {
	backend.Backend
	hidden int
}

func (k *keepsVersions) Remove(ctx context.Context, name string) error {
	if err := k.Backend.Remove(ctx, name); err != nil {
		return err
	}
	if strings.HasPrefix(name, "data/") { // packs only, as S3.HiddenKept
		k.hidden++
	}
	return nil
}

func (k *keepsVersions) HiddenKept() int { return k.hidden }

// When the storage keeps the versions of the removed packs, the run
// message says the data was marked for deletion and the space stays in use
// until the storage lets the versions go, never "freed" (X2, 0.72).
func TestAutoPruneKeptVersions(t *testing.T) {
	ctx := context.Background()
	l := newAutoPruneLab(t)
	kv := &keepsVersions{Backend: l.be}
	r, err := repo.Open(ctx, kv, repo.Password("auto-prune"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	note, failed := l.a.autoPrune(ctx, r, l.run, false)
	if failed || kv.hidden == 0 || strings.Contains(note, "freed") ||
		!strings.Contains(note, "removed the data no backup uses after an earlier failed backup") ||
		!strings.Contains(note, fmt.Sprintf("; %d of them only hidden behind a delete marker", kv.hidden)) ||
		!strings.Contains(note, "space stays in use") || !strings.Contains(note, "Free hidden versions") {
		t.Fatalf("note %q, failed %v, hidden %d", note, failed, kv.hidden)
	}
	// The count is of packs: as many as the prune deleted here, never the
	// index files or notes it hid too (0.73 review L4).
	if !strings.Contains(note, fmt.Sprintf("%s, ", count(kv.hidden, "unused pack", "unused packs"))) {
		t.Errorf("hidden packs %d do not match the packs removed: %q", kv.hidden, note)
	}
	if backend.HiddenKept(kv) != kv.hidden || backend.HiddenKept(l.be) != 0 {
		t.Error("HiddenKept: wrong count")
	}
}

// It runs only when the console allows it (S29, retention not paused, an
// older console), not on immutable storage, not while another client holds
// the repository, and not again after retention pruned anyway.
func TestAutoPruneHeldBack(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		edit func(l *autoPruneLab, run *api.Run) func()
	}{
		{"console did not allow it", func(_ *autoPruneLab, run *api.Run) func() { run.AutoPrune = false; return nil }},
		{"object lock", func(_ *autoPruneLab, run *api.Run) func() { run.Repository.S3LockDays = 30; return nil }},
		{"repository in use", func(l *autoPruneLab, _ *api.Run) func() {
			other := l.open(t)
			lock, err := other.Lock(ctx, false, 0)
			if err != nil {
				t.Fatal(err)
			}
			return func() { _ = lock.Unlock() }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newAutoPruneLab(t)
			run := l.run
			if done := tc.edit(l, &run); done != nil {
				defer done()
			}
			before := l.packs(t)
			if note, _ := l.a.autoPrune(ctx, l.open(t), run, false); strings.Contains(note, "freed") {
				t.Fatalf("pruned: %q", note)
			}
			if after := l.packs(t); after != before {
				t.Errorf("packs: %d before, %d after", before, after)
			}
			l.a.repoMu.Lock()
			pending := !l.a.markLocked(l.repoDir).FailedAt.IsZero()
			l.a.repoMu.Unlock()
			if !pending {
				t.Error("the failure was forgotten without a prune")
			}
		})
	}
	t.Run("retention pruned", func(t *testing.T) {
		l := newAutoPruneLab(t)
		before := l.packs(t)
		if note, _ := l.a.autoPrune(ctx, l.open(t), l.run, true); strings.Contains(note, "freed") {
			t.Fatalf("pruned after retention did: %q", note)
		}
		if after := l.packs(t); after != before {
			t.Errorf("packs: %d before, %d after", before, after)
		}
		l.a.repoMu.Lock()
		defer l.a.repoMu.Unlock()
		if !l.a.markLocked(l.repoDir).FailedAt.IsZero() {
			t.Error("the failure is still pending after retention pruned")
		}
	})
}

// A backup the file lists as running belongs to a process that stopped (a
// crash, a power cut): it counts as failed.
func TestAutoPruneAfterCrash(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "repo-state.json")
	a := &Agent{log: slog.New(slog.NewTextHandler(io.Discard, nil)), RepoStatePath: path}
	run := api.Run{ID: 3, Kind: api.KindBackup, Repository: api.Repository{URL: "sftp://nas/pc1"}}
	a.repoStarted(run) // and the process ends here
	b := &Agent{log: a.log, RepoStatePath: path}
	b.repoMu.Lock()
	m := b.markLocked(run.Repository.URL)
	b.repoMu.Unlock()
	if m.FailedAt.IsZero() || len(m.Running) != 0 {
		t.Fatalf("after a restart: %+v", m)
	}
	if raw, _ := os.ReadFile(path); strings.Contains(string(raw), "nas") {
		t.Errorf("the file names the location: %s", raw)
	}
}

// Temporary files of interrupted uploads older than a day are swept, at
// most once a day per repository; younger ones stay.
func TestAutoPruneSweepsTemporaryFiles(t *testing.T) {
	ctx := context.Background()
	l := newAutoPruneLab(t)
	old := filepath.Join(l.repoDir, "data", "config.tmp-0123456789abcdef")
	young := filepath.Join(l.repoDir, "index.tmp-fedcba9876543210")
	for _, p := range []string{old, young} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	long := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(old, long, long); err != nil {
		t.Fatal(err)
	}
	note, _ := l.a.autoPrune(ctx, l.open(t), l.run, false)
	if !strings.Contains(note, "removed 1 temporary file of interrupted uploads") {
		t.Fatalf("note %q", note)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("old temporary file: %v", err)
	}
	if _, err := os.Stat(young); err != nil {
		t.Errorf("young temporary file: %v", err)
	}
	// Within the day: no second sweep.
	if err := os.Chtimes(young, long, long); err != nil {
		t.Fatal(err)
	}
	if note, _ := l.a.autoPrune(ctx, l.open(t), l.run, false); strings.Contains(note, "temporary") {
		t.Errorf("swept twice in a day: %q", note)
	}
}
