package server

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/archiver"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// 0.75 review S1: removing an agent with "keep the newest backup" follows
// the agent's retention rules. A restore point recovered from an
// interrupted backup is not "the newest backup": the newest complete one
// stays next to it, only the older complete one goes.
func TestAgentRemovalKeepsNewestCompleteBesideRecovered(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	repoDir := filepath.Join(dir, "repo")
	be, err := backend.OpenLocal(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be, repo.Password("pw"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	var sns []*repo.Snapshot
	for i, tags := range [][]string{{"job:1"}, {"job:1"}, append([]string{"job:1"}, repo.RecoveredTags...)} {
		if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte(strings.Repeat(string(rune('a'+i)), 3000)), 0o600); err != nil {
			t.Fatal(err)
		}
		sn, err := archiver.Run(ctx, r, archiver.Options{Paths: []string{src}, Version: "test", NoParent: true, Tags: tags})
		if err != nil {
			t.Fatal(err)
		}
		sns = append(sns, sn)
	}
	var told []string
	msg, ids := keepNewestBackups(ctx, r, repoDir, 0, nil, noOrigins, 0, noLocks, func(id string) { told = append(told, id) })
	if !slices.Equal(told, ids) {
		t.Errorf("told %v, removed %v", told, ids)
	}
	if !slices.Equal(ids, []string{sns[0].ID.String()}) {
		t.Fatalf("removed %v (%s), want only the oldest complete backup %s", ids, msg, sns[0].ID.Short())
	}
	requireBackupsKept(t, repoDir, sns[1:])
}

func noOrigins(context.Context, string) (*repo.Origins, error) { return nil, nil }

// Backups of another console found on the storage can carry the number of a
// job here. They are a group of their own: its newest one stays, and it does
// not push out the newest backup of the job (0.84, S2).
func TestAgentRemovalKeepsImportedApart(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	repoDir := filepath.Join(dir, "repo")
	be, err := backend.OpenLocal(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be, repo.Password("pw"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	var ids []string
	var sns []*repo.Snapshot
	for i := range 4 { // imported, imported, own, own
		if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte(strings.Repeat(string(rune('a'+i)), 3000)), 0o600); err != nil {
			t.Fatal(err)
		}
		sn, err := archiver.Run(ctx, r, archiver.Options{Paths: []string{src}, Version: "test", NoParent: true, Tags: []string{"job:1"}})
		if err != nil {
			t.Fatal(err)
		}
		sns, ids = append(sns, sn), append(ids, sn.ID.String())
	}
	msg, removed := keepNewestBackups(ctx, r, repoDir, 0, ids[:2], noOrigins, 0, noLocks, func(string) {})
	slices.Sort(removed)
	want := []string{ids[0], ids[2]}
	slices.Sort(want)
	if !slices.Equal(removed, want) {
		t.Fatalf("removed %v (%s), want the older one of each console", removed, msg)
	}
	requireBackupsKept(t, repoDir, []*repo.Snapshot{sns[1], sns[3]})
}
