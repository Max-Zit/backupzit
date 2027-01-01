package server_test

import (
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/server"
)

// A scheduled data check or restore test that a user cancels is listed as
// overdue and queued again a day later, not an interval later.
func TestCancelledCheckComesBack(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := e.pool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "0.88.0"); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	tid, _ := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	job, err := e.store.CreateJob(ctx, server.Job{AgentID: agents[0].ID, TargetID: tid, Name: "docs", Paths: []string{"/d"}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO runs(agent_id, job_id, kind, trigger, status, repo_url, target_id, snapshot_id, queued_at, started_at, finished_at)
		VALUES ($1,$2,'backup','manual','success','repo-1',$3,'aa',now()-interval '90 days',now()-interval '90 days',now()-interval '90 days')`, agents[0].ID, job, tid)
	addUser(t, e, "rita", "restore")
	rita, admin := newClient(t, e), newClient(t, e)
	rita.login("rita", "correct-horse-9")
	admin.login("admin", "admin-pass-123")
	sched := server.NewScheduler(e.store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	tick := func() {
		exec(`UPDATE agents SET last_seen_at=now()`)
		sched.Tick(ctx, time.Now())
	}
	runs := func(kind, status string) (ids []int64) {
		list, _ := e.store.ListRuns(ctx, server.RunFilter{Limit: 200})
		for _, r := range list {
			if r.Kind == kind && r.Status == status {
				ids = append(ids, r.ID)
			}
		}
		return ids
	}
	notes := map[string]string{"repo-check": "the check of the stored data on nas is overdue: rita cancelled it", "verify": "the restore test is overdue: rita cancelled it"}
	listed := func(kind string) bool {
		_, _, page := admin.do("GET", "/", nil)
		return strings.Contains(page, notes[kind])
	}
	tick()
	for kind := range notes {
		q := runs(kind, "queued")
		if len(q) != 1 || listed(kind) {
			t.Fatalf("%s: queued %v, listed %v", kind, q, listed(kind))
		}
		if _, loc, _ := rita.do("POST", fmt.Sprintf("/runs/%d/cancel", q[0]), url.Values{}); !strings.Contains(loc, "msg=") {
			t.Fatal(loc)
		}
		tick()
		if q := runs(kind, "queued"); len(q) != 0 {
			t.Errorf("%s: queued again at once", kind)
		}
		if !listed(kind) {
			t.Errorf("%s: not listed", kind)
		}
		exec(`UPDATE runs SET queued_at=queued_at-interval '25 hours', cancel_at=cancel_at-interval '25 hours', finished_at=finished_at-interval '25 hours' WHERE id=$1`, q[0])
		tick()
		if q = runs(kind, "queued"); len(q) != 1 {
			t.Fatalf("%s: not queued a day later: %v", kind, q)
		}
		if listed(kind) {
			t.Errorf("%s: still listed while the next one waits", kind)
		}
	}
}
