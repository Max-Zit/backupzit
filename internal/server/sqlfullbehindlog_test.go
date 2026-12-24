package server_test

import (
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// S2: a scheduled full SQL backup due while a log backup of the same job is
// queued or running waits behind it; it was skipped until its next date.
func TestSQLFullBackupWaitsBehindLog(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := e.store.EnrollAgent(ctx, api.EnrollRequest{Token: token, Hostname: "db1", OS: "windows", Arch: "amd64", Version: "0.79.1"}); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	a := agents[0]
	target, _ := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	job, err := e.store.CreateJob(ctx, server.Job{AgentID: a.ID, TargetID: target, Name: "sql", Kind: server.JobSQL, Paths: []string{"shop"}, Enabled: true,
		Schedule: `{"kind":"interval","every_minutes":60}`, Options: server.JobOptions{SQLLogMinutes: 15}})
	if err != nil {
		t.Fatal(err)
	}
	first, err := e.store.QueueBackup(ctx, job, "manual")
	if err != nil {
		t.Fatal(err)
	}
	claim := func() int64 {
		t.Helper()
		r, err := e.store.ClaimRun(ctx, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		if r == nil {
			return 0
		}
		return r.ID
	}
	done := func(id int64) {
		t.Helper()
		if err := e.store.FinishRun(ctx, a.ID, id, api.RunResult{Status: api.StatusSuccess, SnapshotID: "s"}); err != nil {
			t.Fatal(err)
		}
	}
	if claim() != first {
		t.Fatal("first full backup not handed out")
	}
	done(first)
	ids, err := e.store.QueueDueSQLLogs(ctx, time.Now().Add(20*time.Minute))
	if err != nil || len(ids) != 1 {
		t.Fatalf("log backup: %v %v", ids, err)
	}
	if claim() != ids[0] {
		t.Fatal("log backup not handed out")
	}

	sched := server.NewScheduler(e.store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	sched.StaleAfter = 24 * time.Hour
	now := time.Now().Add(61 * time.Minute)
	sched.Tick(ctx, now)
	full := int64(0)
	_ = e.pool.QueryRow(ctx, `SELECT id FROM runs WHERE job_id=$1 AND kind='sql-backup' AND status='queued'`, job).Scan(&full)
	if full == 0 {
		t.Fatal("the scheduled full backup was skipped because of the log backup")
	}
	// The tick also queued a check of the stored data: not of interest.
	if _, err := e.pool.Exec(ctx, `DELETE FROM runs WHERE kind NOT IN ('sql-backup','sql-log')`); err != nil {
		t.Fatal(err)
	}
	if id := claim(); id != 0 {
		t.Fatalf("run %d handed out while the log backup runs", id)
	}
	if ids, _ := e.store.QueueDueSQLLogs(ctx, now.Add(time.Hour)); len(ids) != 0 {
		t.Error("another log backup queued before the waiting full one")
	}
	done(ids[0])
	if id := claim(); id != full {
		t.Fatalf("after the log backup run %d is handed out, want the full backup %d", id, full)
	}
	if _, err := e.store.QueueBackup(ctx, job, "manual"); err != server.ErrRunActive {
		t.Errorf("a second full backup: %v", err)
	}
}
