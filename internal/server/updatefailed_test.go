package server_test

import (
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
)

// F15 (#110): an agent that still reports the old version well after its
// update run handed the installer over gets that run marked as failed,
// once; an update that took, or one that is still within its grace, stays.
func TestFailedAgentUpdateIsReported(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := e.store.EnrollAgent(ctx, api.EnrollRequest{Token: token, Hostname: "pc1", OS: "windows", Arch: "amd64", Version: "0.63.0"}); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	a := agents[0]
	update := func(ago string) int64 {
		var id int64
		if err := e.pool.QueryRow(ctx, `INSERT INTO runs(agent_id, kind, trigger, status, repo_url, paths, queued_at, started_at, finished_at, notified)
			VALUES($1,'agent-update','manual','success','',$2, now()-$3::interval, now()-$3::interval, now()-$3::interval, true) RETURNING id`,
			a.ID, []string{"backupzit-agent-0.64.0-x64.msi", "0.64.0"}, ago).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	status := func(id int64) (string, string) {
		r, _ := e.store.GetRun(ctx, id)
		return r.Status, r.Message
	}
	// Within the grace: the agent may still be restarting.
	recent := update("2 minutes")
	if err := e.store.CheckFailedUpdate(ctx, a); err != nil {
		t.Fatal(err)
	}
	if st, _ := status(recent); st != "success" {
		t.Errorf("update within its grace: %s", st)
	}
	e.pool.Exec(ctx, `DELETE FROM runs WHERE id=$1`, recent)
	// Half an hour later still 0.63.0: failed, with a hint, and notified again.
	old := update("30 minutes")
	e.store.CheckFailedUpdate(ctx, a)
	st, msg := status(old)
	if st != "failed" || !strings.Contains(msg, "still runs version 0.63.0 after the update to 0.64.0") || !strings.Contains(msg, "Smart App Control") {
		t.Errorf("failed update: %s %q", st, msg)
	}
	var notified bool
	e.pool.QueryRow(ctx, `SELECT notified FROM runs WHERE id=$1`, old).Scan(&notified)
	if notified {
		t.Error("the failure is not sent as a notification")
	}
	// An update that took stays a success.
	e.pool.Exec(ctx, `DELETE FROM runs WHERE id=$1`, old)
	took := update("30 minutes")
	a.Version = "0.64.0"
	e.store.CheckFailedUpdate(ctx, a)
	if st, _ := status(took); st != "success" {
		t.Errorf("update that took: %s", st)
	}
}
