package server_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// #165: a backup started by hand with "Run this job only" (or the API with
// chain=false) does not start the jobs chained after its job; the default
// start, the API without the flag and scheduled runs do.
func TestRunJobWithoutChain(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test"); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	aid := agents[0].ID
	target, _ := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	job := func(name string, sc server.Schedule) int64 {
		id, err := e.store.CreateJob(ctx, server.Job{AgentID: aid, TargetID: target, Name: name, Paths: []string{"/srv"}, Enabled: true, Schedule: sc.Encode()})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	db := job("database", server.Schedule{Kind: server.SchedManual})
	files := job("files", server.Schedule{Kind: server.SchedChain, AfterJob: db, AfterAny: true})
	lone := job("alone", server.Schedule{Kind: server.SchedManual})
	chained := func() int {
		var n int
		e.pool.QueryRow(ctx, `SELECT count(*) FROM runs WHERE job_id=$1 AND trigger='after-job'`, files).Scan(&n)
		return n
	}
	latest := func(j int64) int64 {
		var id int64
		e.pool.QueryRow(ctx, `SELECT max(id) FROM runs WHERE job_id=$1`, j).Scan(&id)
		return id
	}
	// finish runs the newest run of the database job to the end and decides
	// its chain as the console does.
	finish := func(rid int64, st string) {
		t.Helper()
		if r, err := e.store.ClaimRun(ctx, aid); err != nil || r == nil || r.ID != rid {
			t.Fatalf("claim %d: %+v %v", rid, r, err)
		}
		if err := e.store.FinishRun(ctx, aid, rid, api.RunResult{Status: st, SnapshotID: "abc", Message: "x"}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.ChainAfterRun(ctx, rid); err != nil {
			t.Fatal(err)
		}
		// The chained run is not run here: out of the way for the next case.
		e.pool.Exec(ctx, `UPDATE runs SET status='cancelled' WHERE job_id=$1 AND status='queued'`, files)
	}

	// The job page offers both choices only for a job with chained jobs.
	if _, _, body := admin.do("GET", fmt.Sprintf("/jobs/%d", db), nil); !strings.Contains(body, "Run this job only") ||
		!strings.Contains(body, "Run this job and the chained jobs") || strings.Contains(body, "Run backup now") {
		t.Error("job page with a chained job lacks the two choices")
	}
	if _, _, body := admin.do("GET", fmt.Sprintf("/jobs/%d", lone), nil); strings.Contains(body, "Run this job only") || !strings.Contains(body, "Run backup now") {
		t.Error("job page without chained jobs changed")
	}

	cases := []struct {
		name  string
		start func() int64
		want  int // chained runs queued
	}{
		{"button: this job only", func() int64 {
			admin.do("POST", fmt.Sprintf("/jobs/%d/run", db), url.Values{"chain": {"0"}})
			return latest(db)
		}, 0},
		{"button: with the chained jobs", func() int64 {
			admin.do("POST", fmt.Sprintf("/jobs/%d/run", db), nil)
			return latest(db)
		}, 1},
		{"schedule", func() int64 {
			id, _ := e.store.QueueBackup(ctx, db, "schedule")
			return id
		}, 1},
	}
	for _, c := range cases {
		before := chained()
		rid := c.start()
		if rid == 0 {
			t.Fatalf("%s: not queued", c.name)
		}
		finish(rid, api.StatusSuccess)
		if got := chained() - before; got != c.want {
			t.Errorf("%s: %d chained runs, want %d", c.name, got, c.want)
		}
	}

	// A failed run of this job only does not start the jobs that also
	// follow a failure.
	before := chained()
	rid, _ := e.store.QueueBackupOnly(ctx, db, "manual")
	finish(rid, api.StatusFailed)
	if chained() != before {
		t.Error("chained job started after a failed run of this job only")
	}

	// The audit log says so.
	entries, _ := e.store.ListAudit(ctx, 50)
	audited := false
	for _, x := range entries {
		audited = audited || x.Action == "job.run" && strings.Contains(x.Detail, "without the chained jobs")
	}
	if !audited {
		t.Error("run without the chained jobs not in the audit log")
	}

	// The REST API: chain=false runs the job only; without it the chain
	// follows; another value is refused.
	tok := apiToken(t, admin, "operator")
	if code, _ := apiCall(t, e, tok, "POST", fmt.Sprintf("/api/v1/jobs/%d/run?chain=maybe", db)); code != 400 {
		t.Errorf("API chain=maybe: %d", code)
	}
	before = chained()
	if code, body := apiCall(t, e, tok, "POST", fmt.Sprintf("/api/v1/jobs/%d/run?chain=false", db)); code != 202 {
		t.Fatalf("API run chain=false: %d %s", code, body)
	}
	finish(latest(db), api.StatusSuccess)
	if chained() != before {
		t.Error("API chain=false started the chained job")
	}
	if code, body := apiCall(t, e, tok, "POST", fmt.Sprintf("/api/v1/jobs/%d/run", db)); code != 202 {
		t.Fatalf("API run: %d %s", code, body)
	}
	finish(latest(db), api.StatusSuccess)
	if chained() != before+1 {
		t.Error("API run without the flag did not start the chained job")
	}
	entries, _ = e.store.ListAudit(ctx, 50)
	audited = false
	for _, x := range entries {
		audited = audited || x.Action == "api.job_run" && strings.Contains(x.Detail, "without the chained jobs")
	}
	if !audited {
		t.Error("API run without the chained jobs not in the audit log")
	}
}
