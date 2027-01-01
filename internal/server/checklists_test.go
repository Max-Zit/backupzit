package server_test

import (
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/server"
)

// A data check or restore test that is overdue is listed once: as cancelled when
// somebody cancelled it last, and not for a job that has nothing to test.
func TestOverdueAndCancelledListsDoNotOverlap(t *testing.T) {
	x := newFixF(t)
	job, err := x.store.CreateJob(x.ctx, server.Job{AgentID: x.agentID, TargetID: x.target, Name: "docs", Paths: []string{"/data"}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	add := func(kind, status string, daysAgo int, by any) int64 {
		return x.id(t, `INSERT INTO runs(agent_id, job_id, kind, trigger, status, repo_url, target_id, snapshot_id, queued_at, started_at, finished_at, cancel_by, cancel_at)
			SELECT $1,$2,$3,'schedule',$4,'repo',$5,'aa',at,at,at,$7::text, CASE WHEN $7::text IS NOT NULL THEN at END FROM (SELECT now() - make_interval(days => $6) AS at) q RETURNING id`,
			x.agentID, job, kind, status, x.target, daysAgo, by)
	}
	backup := add("backup", "success", 100, nil)
	check := add("repo-check", "cancelled", 3, "ann")
	admin := newClient(t, x.env)
	admin.login("admin", "admin-pass-123")
	lists := func() (overdue, cancelled, test bool) {
		_, _, page := admin.do("GET", "/", nil)
		return strings.Contains(page, "data check overdue"), strings.Contains(page, "the check of the stored data on nas is overdue: ann cancelled it"),
			strings.Contains(page, "the restore test is overdue: ann cancelled it")
	}
	if o, c, _ := lists(); o || !c {
		t.Errorf("cancelled last: overdue %v, cancelled %v", o, c)
	}
	// The next one waited until the hours for checks were over, and one before
	// was interrupted: neither is a check.
	add("repo-check", "cancelled", 1, nil)
	cut := add("repo-check", "failed", 5, nil)
	x.exec(t, `UPDATE runs SET stale_failed=true WHERE id=$1`, cut)
	if o, c, _ := lists(); o || !c {
		t.Errorf("then expired by the console: overdue %v, cancelled %v", o, c)
	}
	x.exec(t, `DELETE FROM runs WHERE id=$1`, check)
	if o, c, _ := lists(); !o || c {
		t.Errorf("never cancelled by a user: overdue %v, cancelled %v", o, c)
	}
	add("verify", "cancelled", 2, "ann")
	if _, _, v := lists(); !v {
		t.Error("the cancelled restore test is not listed")
	}
	x.exec(t, `UPDATE runs SET expired=true WHERE id=$1`, backup)
	if _, _, v := lists(); v {
		t.Error("a restore test of a job without a backup stays listed")
	}
}
