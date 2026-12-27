package agent

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/restorer"
)

// #188 + G1 + X1: a source that does not exist is left out with a warning,
// the others are backed up, and the job's retention (and the automatic
// prune) does not run while it would remove an older backup that holds the
// missing source, so a drive gone for long loses no backup. With every
// source back, retention runs again.
func TestMissingSourceSkippedAndRetentionKept(t *testing.T) {
	ctx := context.Background()
	l := newAutoPruneLab(t)
	l.run.Repository.Password = "auto-prune"
	l.run.Retention = &repo.RetentionPolicy{KeepLast: 1}
	gone := filepath.Join(l.dir, "gone")
	missing := filepath.Join(gone, "data")
	if err := os.MkdirAll(missing, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(missing, "a.txt"), []byte("held"), 0o600); err != nil {
		t.Fatal(err)
	}
	run := l.run
	run.Paths = []string{l.src, missing}
	if res := l.a.backup(ctx, run); res.Status != api.StatusSuccess {
		t.Fatalf("first backup: %s: %s", res.Status, res.Message)
	}
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}
	before := l.packs(t)

	run.Paths = []string{"\uFEFF" + l.src, missing} // a BOM from a copied line (#188)
	res := l.a.backup(ctx, run)
	if res.Status != api.StatusWarning || res.SnapshotID == "" {
		t.Fatalf("status %s, snapshot %q: %s", res.Status, res.SnapshotID, res.Message)
	}
	if !strings.Contains(res.Message, "Not found, so not backed up: "+missing+".") ||
		!strings.Contains(res.Message, "Older backups were kept: a source of the job could not be read") {
		t.Errorf("message %q", res.Message)
	}
	if len(res.Forgotten) > 0 || strings.Contains(res.Message, "freed") || l.packs(t) < before {
		t.Fatalf("something was deleted: forgotten %v, packs %d -> %d, %q", res.Forgotten, before, l.packs(t), res.Message)
	}
	sn, err := l.open(t).LoadSnapshot(ctx, res.SnapshotID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(sn.Paths, []string{l.src}) || sn.Stats.Files != 2 {
		t.Errorf("snapshot paths %v, files %d", sn.Paths, sn.Stats.Files)
	}
	// Still gone: the backup that holds it stays.
	if res = l.a.backup(ctx, run); len(res.Forgotten) > 0 || !strings.Contains(res.Message, "Older backups were kept") {
		t.Fatalf("second run without the source: forgotten %v: %s", res.Forgotten, res.Message)
	}

	// Every source there again: retention runs.
	run.Paths = []string{l.src}
	res = l.a.backup(ctx, run)
	if res.Status != api.StatusSuccess || len(res.Forgotten) != 3 || strings.Contains(res.Message, "Older backups were kept") {
		t.Fatalf("status %s, forgotten %v: %s", res.Status, res.Forgotten, res.Message)
	}
}

// X1: a source that no backup of the job holds (a folder only some agents
// of a job have, a pattern that never matched) keeps nothing: the run is a
// warning as in 0.77 and retention runs.
func TestNeverPresentSourceRetentionRuns(t *testing.T) {
	ctx := context.Background()
	l := newAutoPruneLab(t)
	l.run.Repository.Password = "auto-prune"
	l.run.Retention = &repo.RetentionPolicy{KeepLast: 1}
	never, pattern := filepath.Join(l.dir, "never"), filepath.Join(l.dir, "opt", "*")
	run := l.run
	run.Paths = []string{l.src, never, pattern}
	res := l.a.backup(ctx, run)
	if res.Status != api.StatusWarning || !strings.Contains(res.Message, "Not found, so not backed up: "+never+".") ||
		!strings.Contains(res.Message, "Nothing matched "+pattern+".") {
		t.Fatalf("status %s: %s", res.Status, res.Message)
	}
	if len(res.Forgotten) != 1 || strings.Contains(res.Message, "Older backups were kept") {
		t.Fatalf("retention did not run: forgotten %v: %s", res.Forgotten, res.Message)
	}

	// A pattern that matched before and now matches nothing keeps the
	// backup that holds what it matched.
	app := filepath.Join(l.dir, "opt", "app")
	if err := os.MkdirAll(app, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(app, "x"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if res = l.a.backup(ctx, run); len(res.Forgotten) != 1 {
		t.Fatalf("with the pattern matching: forgotten %v: %s", res.Forgotten, res.Message)
	}
	if err := os.RemoveAll(app); err != nil {
		t.Fatal(err)
	}
	if res = l.a.backup(ctx, run); len(res.Forgotten) > 0 || !strings.Contains(res.Message, "Older backups were kept") {
		t.Fatalf("pattern gone: forgotten %v: %s", res.Forgotten, res.Message)
	}
}

// Only when no source exists at all does the backup fail.
func TestAllSourcesMissingFails(t *testing.T) {
	l := newAutoPruneLab(t)
	l.run.Repository.Password = "auto-prune"
	run := l.run
	a, b := filepath.Join(l.dir, "x"), filepath.Join(l.dir, "y", "*")
	run.Paths = []string{a, b}
	res := l.a.backup(context.Background(), run)
	if res.Status != api.StatusFailed || !strings.Contains(res.Message, "Nothing to back up") ||
		!strings.Contains(res.Message, a) || !strings.Contains(res.Message, b) {
		t.Fatalf("status %s: %s", res.Status, res.Message)
	}
}

// Jobs saved before 0.78 keep their invisible characters; the agent drops
// them, but a path that exists as written stays as it is.
func TestCleanSources(t *testing.T) {
	dir := t.TempDir()
	got := cleanSources([]string{"\uFEFF{users}/Documents", "\u00a0" + dir, "\u200b", dir})
	if want := []string{"{users}/Documents", dir, dir}; !slices.Equal(got, want) {
		t.Fatalf("cleanSources = %q, want %q", got, want)
	}
	if got := cleanExcludes([]string{"*.tmp\u00a0", "\u2060"}); !slices.Equal(got, []string{"*.tmp"}) {
		t.Fatalf("cleanExcludes = %q", got)
	}
	exist, missing := existingSources([]string{dir, filepath.Join(dir, "no"), filepath.Join(dir, "no", "deeper")})
	if !slices.Equal(exist, []string{dir}) || len(missing) != 2 {
		t.Fatalf("exist %v, missing %v", exist, missing)
	}
}

// X4: a restore elsewhere names the programs that lost their setuid/setgid
// bits or file capabilities, besides the device nodes left out.
func TestElsewhereMessage(t *testing.T) {
	if m := elsewhereMessage(&restorer.Stats{}); m != "" {
		t.Errorf("nothing left out: %q", m)
	}
	m := elsewhereMessage(&restorer.Stats{DevicesSkipped: 2, PrivilegesRemoved: 3})
	if !strings.Contains(m, "2 device nodes were not restored") || !strings.Contains(m, "3 programs were restored without set-user-ID/set-group-ID bits or file capabilities") {
		t.Errorf("message %q", m)
	}
	if m := elsewhereMessage(&restorer.Stats{PrivilegesRemoved: 1}); !strings.HasPrefix(m, "1 program was restored without") {
		t.Errorf("message %q", m)
	}
}

// The console's records change nothing about it: the backup just made counts as
// a regular one already when it is decided whether retention would remove the
// last backup with the missing source (review of 0.83).
func TestMissingSourceKeptWithOrigins(t *testing.T) {
	ctx := context.Background()
	l := newAutoPruneLab(t)
	l.run.Repository.Password = "auto-prune"
	missing := filepath.Join(l.dir, "drive")
	if err := os.MkdirAll(missing, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(missing, "a.txt"), []byte("held"), 0o600); err != nil {
		t.Fatal(err)
	}
	run := l.run
	run.Retention = &repo.RetentionPolicy{KeepLast: 1}
	run.Paths = []string{l.src, missing}
	first := l.a.backup(ctx, run)
	if first.SnapshotID == "" {
		t.Fatal(first.Message)
	}
	if err := os.RemoveAll(missing); err != nil {
		t.Fatal(err)
	}
	run.Origins = []repo.Origin{{ID: first.SnapshotID, From: 0, To: math.MaxInt32}}
	res := l.a.backup(ctx, run)
	if len(res.Forgotten) != 0 || !strings.Contains(res.Message, "Older backups were kept") {
		t.Fatalf("the last backup with the source went: %v: %s", res.Forgotten, res.Message)
	}
}
