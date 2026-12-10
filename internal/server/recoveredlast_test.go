package server_test

import (
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/server"
)

// A restore point recovered from an interrupted backup (trigger
// 'recovered', status warning, finished when the interrupted run did) holds
// only the folders that backup had finished: it is not the job's last good
// backup for the missed-schedule check, the dashboard coverage and RPO, the
// Prometheus metric or the anomaly baseline (0.73 second review R73-2).
func TestRecoveredPointIsNotLastGoodBackup(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	target, err := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	var agentID, jobID int64
	if err := e.pool.QueryRow(ctx, `INSERT INTO agents(uuid, secret_hash, hostname, repo_dir, os, arch, version, last_seen_at)
		VALUES('rec-1', 'x', 'pc', 'pc', 'linux', 'amd64', '1', now()) RETURNING id`).Scan(&agentID); err != nil {
		t.Fatal(err)
	}
	if err := e.pool.QueryRow(ctx, `INSERT INTO jobs(agent_id, target_id, name, paths, schedule, enabled, kind)
		VALUES($1, $2, 'docs', ARRAY['/data'], '', true, 'files') RETURNING id`, agentID, target).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	good := time.Now().Add(-48 * time.Hour).UTC().Truncate(time.Second)
	cut := time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Second)
	insert := func(status, trigger string, finished time.Time) int64 {
		t.Helper()
		var id int64
		if err := e.pool.QueryRow(ctx, `INSERT INTO runs(agent_id, job_id, kind, status, trigger, repo_url, target_id, queued_at, started_at, finished_at, stats, notified, chat_notified)
			VALUES($1, $2, 'backup', $3, $4, '/repo', $5, $6, $6, $6, '{"files_new":1}', true, true) RETURNING id`,
			agentID, jobID, status, trigger, target, finished).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	insert("success", "schedule", good)
	failed := insert("failed", "schedule", cut)
	if _, err := e.pool.Exec(ctx, `INSERT INTO runs(agent_id, job_id, kind, status, trigger, repo_url, target_id, queued_at, started_at, finished_at, stats, recover_of, notified, chat_notified)
		SELECT agent_id, job_id, 'backup', 'warning', 'recovered', repo_url, target_id, queued_at, started_at, finished_at, '{"files_new":1}', id, true, true
		FROM runs WHERE id=$1`, failed); err != nil {
		t.Fatal(err)
	}

	sched, coverage, metric, baseline, err := e.store.LastGoodForTest(ctx, jobID)
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]time.Time{"missed schedule": sched, "coverage": coverage, "metric": metric} {
		if !got.Equal(good) {
			t.Errorf("%s: last good backup %v, want %v (the recovered point counted)", name, got, good)
		}
	}
	if baseline != 1 {
		t.Errorf("anomaly baseline has %d runs, want 1 (the recovered point counted)", baseline)
	}
}
