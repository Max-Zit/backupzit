package server_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/server"
)

// #109: a job with a successful backup is not reported as "no successful
// backup yet", also when the console cannot read the jobs' newest backups
// (then nothing about missed backups is claimed at all).
func TestAttentionNoFalseNeverBackedUp(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "0.64.0"); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	target, _ := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	every := server.Schedule{Kind: server.SchedInterval, EveryMinutes: 60}.Encode()
	good, _ := e.store.CreateJob(ctx, server.Job{AgentID: agents[0].ID, TargetID: target, Name: "backed-up", Paths: []string{"/srv"}, Enabled: true, Schedule: every})
	if _, err := e.store.CreateJob(ctx, server.Job{AgentID: agents[0].ID, TargetID: target, Name: "never-ran", Paths: []string{"/home"}, Enabled: true, Schedule: every}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE jobs SET created_at=now() - interval '3 days'`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, status, repo_url, target_id, snapshot_id, queued_at, started_at, finished_at)
		VALUES($1, $2, 'backup', 'schedule', 'success', '', $3, 'abcd', now() - interval '10 minutes', now() - interval '10 minutes', now() - interval '5 minutes')`,
		agents[0].ID, good, target); err != nil {
		t.Fatal(err)
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	_, _, body := admin.do("GET", "/", nil)
	if strings.Contains(body, "<b>backed-up</b></a> — no successful backup yet") {
		t.Error("a job with a successful backup is reported as never backed up")
	}
	if !strings.Contains(body, "<b>never-ran</b></a> — no successful backup yet") {
		t.Error("the job that never ran is not reported")
	}
	// Reading the newest backups fails: no job is claimed to have none.
	e.store.FailJobCoverage(errors.New("test: coverage query failed"))
	code, _, body := admin.do("GET", "/", nil)
	if code != 200 {
		t.Fatalf("dashboard: %d", code)
	}
	if strings.Contains(body, "no successful backup yet") {
		t.Errorf("dashboard (%d) claims missing backups although it could not read them", code)
	}
}
