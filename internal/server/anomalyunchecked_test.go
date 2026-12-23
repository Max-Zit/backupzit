package server_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/server"
)

// L4: a backup that could not be compared with the earlier ones pauses
// retention, as a suspicious one does; imported backups that could not be
// listed are reported to the caller, which then hands out no retention.
func TestUncheckedBackupPausesRetention(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := e.store.EnrollAgent(ctx, api.EnrollRequest{Token: token, Hostname: "fs1", OS: "linux", Arch: "amd64", Version: "0.79.1"}); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	target, _ := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	job, err := e.store.CreateJob(ctx, server.Job{AgentID: agents[0].ID, TargetID: target, Name: "data", Paths: []string{"/srv"}, Enabled: true, Retention: repo.RetentionPolicy{KeepLast: 3}})
	if err != nil {
		t.Fatal(err)
	}
	id, err := e.store.QueueBackup(ctx, job, "manual")
	if err != nil {
		t.Fatal(err)
	}
	run, err := e.store.ClaimRun(ctx, agents[0].ID)
	if err != nil || run == nil {
		t.Fatal(run, err)
	}
	gone, cancel := context.WithCancel(ctx)
	cancel()
	if err := e.srv.AddForeign(gone, run, &api.Run{}); err == nil {
		t.Error("imported backups that could not be listed are not reported")
	}

	// The comparison reads this column; nothing else here does.
	if _, err := e.pool.Exec(ctx, `ALTER TABLE jobs RENAME COLUMN scope_grew_at TO scope_grew_gone`); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(repo.SnapshotStats{Files: 10})
	if err := e.store.FinishRun(ctx, agents[0].ID, id, api.RunResult{Status: api.StatusSuccess, SnapshotID: "s", Stats: raw}); err != nil {
		t.Fatal(err)
	}
	var why string
	var hold bool
	if err := e.pool.QueryRow(ctx, `SELECT r.anomaly, j.retention_hold FROM runs r JOIN jobs j ON j.id=r.job_id WHERE r.id=$1`, id).Scan(&why, &hold); err != nil {
		t.Fatal(err)
	}
	if why == "" || !hold {
		t.Errorf("reason %q, retention paused %v", why, hold)
	}
}
