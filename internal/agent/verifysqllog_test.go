package agent

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// A restore test of a log backup (the newest copy of a database job) tests the
// job's newest full backup.
func TestRestoreTestOfLogTakesFull(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "repo")
	be, err := backend.OpenLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be, repo.Password("verify-test"))
	if err != nil {
		t.Fatal(err)
	}
	tree, err := r.SaveTree(ctx, &repo.Tree{})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	save := func(kind, job string, hoursAgo int) string {
		id, err := r.SaveSnapshot(ctx, &repo.Snapshot{Time: now.Add(-time.Duration(hoursAgo) * time.Hour), Hostname: "db", Tags: []string{"run:1", job}, SQL: &repo.SQLBackup{Kind: kind}, Tree: tree})
		if err != nil {
			t.Fatal(err)
		}
		return id.String()
	}
	save("full", "job:5", 30)
	save("full", "job:5", 20)
	save("full", "job:6", 2) // another job's
	log := save("log", "job:5", 1)
	lone := save("log", "job:7", 1)
	r.Close()
	a := &Agent{log: slog.New(slog.DiscardHandler)}
	test := func(id string) api.RunResult {
		return a.verifyRun(ctx, api.Run{Kind: api.KindVerify, Repository: api.Repository{URL: dir, Password: "verify-test"}, SnapshotID: id, VerifyFiles: 1, VerifyMaxBytes: 1 << 20})
	}
	want := "tested was the newest full backup of the databases (" + now.Add(-20*time.Hour).Local().Format("2006-01-02 15:04") + ")"
	if res := test(log); res.Status != api.StatusSuccess || !strings.Contains(res.Message, want) {
		t.Errorf("%s %q, want %q", res.Status, res.Message, want)
	}
	if res := test(lone); res.Status != api.StatusSuccess || strings.Contains(res.Message, "full backup") {
		t.Errorf("a log backup without a full one: %s %q", res.Status, res.Message)
	}
}
