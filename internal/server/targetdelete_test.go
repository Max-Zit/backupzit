package server_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// #189: deleting a storage target expires the restore points stored on it,
// so they leave the restore pages; restore points of other targets stay.
func TestDeleteTargetExpiresItsRestorePoints(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	dir := t.TempDir()
	gone, err := e.store.CreateTarget(ctx, server.Target{Name: "old nas", Kind: "local", URL: filepath.Join(dir, "a")})
	if err != nil {
		t.Fatal(err)
	}
	kept, err := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: filepath.Join(dir, "b")})
	if err != nil {
		t.Fatal(err)
	}
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := e.store.EnrollAgent(ctx, api.EnrollRequest{Token: token, Hostname: "hv1", OS: "windows", Arch: "amd64", Version: "test"}); err != nil {
		t.Fatal(err)
	}
	for _, tid := range []int64{gone, kept} {
		if _, err := e.pool.Exec(ctx, `INSERT INTO runs(agent_id, kind, trigger, status, repo_url, target_id, snapshot_id, started_at, finished_at)
			SELECT id, 'vm-backup', 'manual', 'success', 'x', $1, 'abcd', now(), now() FROM agents LIMIT 1`, tid); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.store.DeleteTarget(ctx, gone); err != nil {
		t.Fatal(err)
	}
	var orphan, other bool
	if err := e.pool.QueryRow(ctx, `SELECT expired FROM runs WHERE target_id IS NULL`).Scan(&orphan); err != nil {
		t.Fatal(err)
	}
	if err := e.pool.QueryRow(ctx, `SELECT expired FROM runs WHERE target_id=$1`, kept).Scan(&other); err != nil {
		t.Fatal(err)
	}
	if !orphan || other {
		t.Fatalf("after deleting the target: its restore point expired=%v, another target's expired=%v", orphan, other)
	}
}
