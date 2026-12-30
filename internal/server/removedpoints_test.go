package server_test

import (
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/archiver"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/server"
)

// A deleted restore point leaves the console as soon as it is gone from the
// storage, not once its space is freed, and one that is gone already does
// not stop the deletion of the others.
func TestDeletedPointsLeaveAtOnce(t *testing.T) {
	x := newRemoveEnv(t, "0.85.0")
	ctx := x.e.ctx
	targets, _ := x.e.store.ListTargets(ctx)
	tg := targets[0]
	dir := filepath.Join(t.TempDir(), "repo")
	be, err := backend.OpenLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be, repo.Password(tg.RecoveryKey))
	if err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	writeTree(t, src)
	runs := x.e.count(t, `SELECT count(*) FROM runs`)
	var ids []string
	for i := range runs {
		sn, err := archiver.Run(ctx, r, archiver.Options{Paths: []string{src}})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, sn.ID.String())
		if _, err := x.e.pool.Exec(ctx, `UPDATE runs SET repo_url=$1, snapshot_id=$2 WHERE id=(SELECT id FROM runs ORDER BY id OFFSET $3 LIMIT 1)`, dir, ids[i], i); err != nil {
			t.Fatal(err)
		}
	}
	first, _ := repo.ParseID(ids[0])
	if err := r.RemoveSnapshot(ctx, first); err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	immutable := tg
	immutable.S3LockDays = 7
	if detail, removed := x.e.srv.DeleteSnapshotsForTest(ctx, immutable, dir, ids[:1]); len(removed) != 0 {
		t.Errorf("a point missing on immutable storage counts as deleted: %s", detail)
	}
	detail, removed := x.e.srv.DeleteSnapshotsForTest(ctx, tg, dir, ids[:2])
	if len(removed) != 2 || !strings.HasPrefix(detail, "deleted 2 ") {
		t.Errorf("deletion: %s, %v", detail, removed)
	}
	if n := x.e.count(t, `SELECT count(*) FROM runs WHERE expired`); n != 2 {
		t.Errorf("%d restore points left the console, want 2", n)
	}
}

// The console stopped while it deleted the backups of a removed agent: it
// goes on after the start.
func TestCleanupGoesOnAfterRestart(t *testing.T) {
	x := newRemoveEnv(t, "0.85.0")
	ctx := x.e.ctx
	if _, err := x.e.pool.Exec(ctx, `INSERT INTO repo_cleanups(agent, target_id, repo_url, backups, requested_by) SELECT DISTINCT 'PC-17', target_id, repo_url, 'last', 'admin' FROM runs`); err != nil {
		t.Fatal(err)
	}
	server.ResumeCleanupsAtOnce(t)
	x.e.srv.ResumeCleanups(ctx)
	x.e.srv.WaitCleanups()
	if n := x.snapshots(t); n != 1 {
		t.Errorf("%d backups left, want 1", n)
	}
	if n := x.e.count(t, `SELECT count(*) FROM runs WHERE expired`); n != 2 {
		t.Errorf("%d restore points left the console, want 2", n)
	}
	if n := x.e.count(t, `SELECT count(*) FROM repo_cleanups`); n != 0 {
		t.Errorf("%d clean-ups still noted", n)
	}

	// Connected to a reinstalled computer: nothing is deleted any more.
	noted := x.e.count(t, `INSERT INTO repo_cleanups(agent, target_id, repo_url, backups) SELECT DISTINCT 'PC-17', target_id, repo_url, 'all' FROM runs RETURNING id`)
	if err := x.e.store.CleanupStillWantedForTest(ctx, int64(noted)); err != nil {
		t.Errorf("a noted clean-up: %v", err)
	}
	token, _, _ := x.e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := x.e.store.EnrollAgent(ctx, api.EnrollRequest{Token: token, Hostname: x.host, OS: "windows", Arch: "amd64", Version: "0.85.0"}); err != nil {
		t.Fatal(err)
	}
	if _, err := x.e.pool.Exec(ctx, `UPDATE agents SET removed_at=now() WHERE id=$1`, x.agentID); err != nil {
		t.Fatal(err)
	}
	again := x.e.count(t, `SELECT id FROM agents WHERE removed_at IS NULL`)
	if _, loc, _ := x.admin.do("POST", fmt.Sprintf("/agents/%d/adopt", again), url.Values{"removed": {fmt.Sprint(x.agentID)}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("connect: %s", loc)
	}
	if err := x.e.store.CleanupStillWantedForTest(ctx, int64(noted)); err == nil {
		t.Error("the clean-up goes on after Connect")
	}
	x.e.srv.ResumeCleanups(ctx)
	x.e.srv.WaitCleanups()
	if n := x.snapshots(t); n != 1 {
		t.Errorf("%d backups left after Connect, want 1", n)
	}

	// Another agent works in the repository since: nothing is deleted.
	if _, err := x.e.pool.Exec(ctx, `INSERT INTO repo_cleanups(agent, target_id, repo_url, backups, created_at) SELECT DISTINCT 'PC-17', target_id, repo_url, 'all', now() - interval '1 day' FROM runs`); err != nil {
		t.Fatal(err)
	}
	x.e.srv.ResumeCleanups(ctx)
	x.e.srv.WaitCleanups()
	if n := x.snapshots(t); n != 1 {
		t.Errorf("%d backups left in a repository in use again, want 1", n)
	}
}
