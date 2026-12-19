package agent

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/repo"
)

// #188 + G1: a source that does not exist is left out with a warning, the
// others are backed up, and the job's retention (and the automatic prune)
// does not run, so a drive gone for long loses no backup. With every source
// back, retention runs again.
func TestMissingSourceSkippedAndRetentionKept(t *testing.T) {
	ctx := context.Background()
	l := newAutoPruneLab(t)
	l.run.Repository.Password = "auto-prune"
	l.run.Retention = &repo.RetentionPolicy{KeepLast: 1}
	before := l.packs(t)
	missing := filepath.Join(l.dir, "gone", "data")

	run := l.run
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

	// Every source there again: retention runs.
	run.Paths = []string{l.src}
	res = l.a.backup(ctx, run)
	if res.Status != api.StatusSuccess || len(res.Forgotten) != 2 || strings.Contains(res.Message, "Older backups were kept") {
		t.Fatalf("status %s, forgotten %v: %s", res.Status, res.Forgotten, res.Message)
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
