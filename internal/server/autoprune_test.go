package server_test

import (
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/server"
)

// 0.72 (idea from gtawelt, #143): the agent may free what an interrupted
// backup left only when the console allows it: not while an agent using
// the repository has a clock its locks cannot be judged by (S29), and not
// while retention of the job is paused after a suspicious backup.
func TestAutoPruneAllowedByConsole(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := e.store.EnrollAgent(ctx, api.EnrollRequest{Token: token, Hostname: "fs1", OS: "linux", Arch: "amd64", Version: "0.72.0"}); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	target, _ := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	jobID, err := e.store.CreateJob(ctx, server.Job{AgentID: agents[0].ID, TargetID: target, Name: "data", Paths: []string{"/srv/a"}, Enabled: true, Retention: repo.RetentionPolicy{KeepLast: 3}})
	if err != nil {
		t.Fatal(err)
	}
	handed := func() *api.Run {
		t.Helper()
		e.pool.Exec(ctx, `UPDATE runs SET status='failed' WHERE status='queued'`)
		rid, err := e.store.QueueBackup(ctx, jobID, "manual")
		if err != nil {
			t.Fatal(err)
		}
		ar, err := e.srv.APIRun(ctx, rid)
		if err != nil {
			t.Fatal(err)
		}
		return ar
	}
	if ar := handed(); !ar.AutoPrune || ar.Retention == nil {
		t.Fatal("a backup with nothing in the way may not prune")
	}
	// Retention prunes under the same locks (S6): it waits too, and the run
	// says so.
	e.srv.SetAgentClockOffset(agents[0].ID, 20*time.Minute)
	ar := handed()
	if ar.AutoPrune || ar.Retention != nil {
		t.Error("allowed while the agent's clock is 20 minutes off")
	}
	res := api.RunResult{Status: api.StatusSuccess, Message: "Done"}
	e.srv.RetentionSkipNote(ar.ID, &res)
	if !strings.Contains(res.Message, "Retention skipped: the clock of fs1 is off by ") {
		t.Errorf("message %q", res.Message)
	}
	e.srv.SetAgentClockOffset(agents[0].ID, time.Minute)
	if ar := handed(); !ar.AutoPrune || ar.Retention == nil {
		t.Error("not allowed with the clock right again")
	}
	if _, err := e.pool.Exec(ctx, `UPDATE jobs SET retention_hold=true WHERE id=$1`, jobID); err != nil {
		t.Fatal(err)
	}
	if ar := handed(); ar.AutoPrune {
		t.Error("allowed while retention is paused after a suspicious backup")
	}
}
