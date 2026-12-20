package server_test

import (
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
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

// #165: copies set to run after each backup still follow a backup started
// with "Run this job only", but the jobs chained after the copy job do not
// (the user asked for no chain); after a normal start they do.
func TestRunJobWithoutChainCopies(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	cfg, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test")
	if err != nil {
		t.Fatal(err)
	}
	ag := agent.New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), "test")
	ag.VSS = false
	agents, _ := e.store.ListAgents(ctx)
	aid := agents[0].ID
	primary, _ := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: filepath.Join(t.TempDir(), "nas")})
	second, _ := e.store.CreateTarget(ctx, server.Target{Name: "usb", Kind: "local", URL: filepath.Join(t.TempDir(), "usb")})
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	db, err := e.store.CreateJob(ctx, server.Job{AgentID: aid, TargetID: primary, Name: "files", Paths: []string{src}, Enabled: true,
		Schedule: server.Schedule{Kind: server.SchedManual}.Encode()})
	if err != nil {
		t.Fatal(err)
	}
	cp, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobCopy, AgentID: aid, TargetID: second, Name: "files copy", SourceJobID: &db, Enabled: true,
		Schedule: server.Schedule{Kind: server.SchedAfter}.Encode()})
	if err != nil {
		t.Fatal(err)
	}
	after, err := e.store.CreateJob(ctx, server.Job{AgentID: aid, TargetID: primary, Name: "after copy", Paths: []string{src}, Enabled: true,
		Schedule: server.Schedule{Kind: server.SchedChain, AfterJob: cp, AfterAny: true}.Encode()})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name    string
		queue   func() (int64, error)
		noChain bool
	}{
		{"this job only", func() (int64, error) { return e.store.QueueBackupOnly(ctx, db, "manual") }, true},
		{"with the chained jobs", func() (int64, error) { return e.store.QueueBackup(ctx, db, "manual") }, false},
	} {
		if _, err := c.queue(); err != nil {
			t.Fatal(err)
		}
		runAgent(t, ag) // the backup; its copy is queued when it finishes
		var copyRun int64
		var noChain bool
		if err := e.pool.QueryRow(ctx, `SELECT id, no_chain FROM runs WHERE job_id=$1 AND status='queued'`, cp).Scan(&copyRun, &noChain); err != nil {
			t.Fatalf("%s: copy not queued: %v", c.name, err)
		}
		if noChain != c.noChain {
			t.Errorf("%s: copy run no_chain=%v", c.name, noChain)
		}
		runAgent(t, ag) // the copy; the console decides its chain
		if r, err := e.store.GetRun(ctx, copyRun); err != nil || r.Status != api.StatusSuccess {
			t.Fatalf("%s: copy run %+v %v", c.name, r, err)
		}
		var chained int
		if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM runs WHERE job_id=$1 AND trigger='after-job'`, after).Scan(&chained); err != nil {
			t.Fatal(err)
		}
		if want := map[bool]int{true: 0, false: 1}[c.noChain]; chained != want {
			t.Errorf("%s: %d runs chained after the copy, want %d", c.name, chained, want)
		}
		if _, err := e.pool.Exec(ctx, `DELETE FROM runs WHERE job_id=$1`, after); err != nil {
			t.Fatal(err)
		}
	}
}

// 0.76 F7: when whether a run was started with "Run this job only" cannot
// be read (a database error), its chained jobs are not started, the error
// is returned for the log, and the run says why.
func TestChainNotStartedWhenRunOnlyUnreadable(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test"); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	aid := agents[0].ID
	target, _ := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	db, err := e.store.CreateJob(ctx, server.Job{AgentID: aid, TargetID: target, Name: "database", Paths: []string{"/srv"}, Enabled: true,
		Schedule: server.Schedule{Kind: server.SchedManual}.Encode()})
	if err != nil {
		t.Fatal(err)
	}
	files, err := e.store.CreateJob(ctx, server.Job{AgentID: aid, TargetID: target, Name: "files", Paths: []string{"/srv"}, Enabled: true,
		Schedule: server.Schedule{Kind: server.SchedChain, AfterJob: db, AfterAny: true}.Encode()})
	if err != nil {
		t.Fatal(err)
	}
	rid, err := e.store.QueueBackup(ctx, db, "schedule")
	if err != nil {
		t.Fatal(err)
	}
	if r, err := e.store.ClaimRun(ctx, aid); err != nil || r == nil || r.ID != rid {
		t.Fatalf("claim %d: %+v %v", rid, r, err)
	}
	if err := e.store.FinishRun(ctx, aid, rid, api.RunResult{Status: api.StatusSuccess, SnapshotID: "abc", Message: "done"}); err != nil {
		t.Fatal(err)
	}
	// The column that tells it is gone: the read fails, nothing else does.
	if _, err := e.pool.Exec(ctx, `ALTER TABLE runs RENAME COLUMN no_chain TO no_chain_unreadable`); err != nil {
		t.Fatal(err)
	}
	ids, err := e.store.ChainAfterRun(ctx, rid)
	if err == nil || len(ids) != 0 {
		t.Errorf("chain decided without knowing: ids %v, err %v", ids, err)
	}
	var n int
	e.pool.QueryRow(ctx, `SELECT count(*) FROM runs WHERE job_id=$1`, files).Scan(&n)
	if n != 0 {
		t.Errorf("%d chained runs started", n)
	}
	var msg string
	e.pool.QueryRow(ctx, `SELECT message FROM runs WHERE id=$1`, rid).Scan(&msg)
	if !strings.HasPrefix(msg, "done — ") || !strings.Contains(msg, "chained after this job were not started") {
		t.Errorf("run message %q", msg)
	}
}

// 0.77 F4: in a backup split over several proxies too, the "after each
// backup" copies follow when whether the start was "Run this job only"
// cannot be read, without their chains (as after a backup in one run);
// the chained jobs are not started and the run says why.
func TestSplitBackupCopiesWhenRunOnlyUnreadable(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test"); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	aid := agents[0].ID
	target, _ := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	second, _ := e.store.CreateTarget(ctx, server.Target{Name: "usb", Kind: "local", URL: t.TempDir()})
	db, err := e.store.CreateJob(ctx, server.Job{AgentID: aid, TargetID: target, Name: "vms", Paths: []string{"/srv"}, Enabled: true,
		Schedule: server.Schedule{Kind: server.SchedManual}.Encode()})
	if err != nil {
		t.Fatal(err)
	}
	cp, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobCopy, AgentID: aid, TargetID: second, Name: "vms copy", SourceJobID: &db, Enabled: true,
		Schedule: server.Schedule{Kind: server.SchedAfter}.Encode()})
	if err != nil {
		t.Fatal(err)
	}
	chained, err := e.store.CreateJob(ctx, server.Job{AgentID: aid, TargetID: target, Name: "after", Paths: []string{"/srv"}, Enabled: true,
		Schedule: server.Schedule{Kind: server.SchedChain, AfterJob: db, AfterAny: true}.Encode()})
	if err != nil {
		t.Fatal(err)
	}
	rid, err := e.store.QueueBackup(ctx, db, "schedule")
	if err != nil {
		t.Fatal(err)
	}
	if r, err := e.store.ClaimRun(ctx, aid); err != nil || r == nil || r.ID != rid {
		t.Fatalf("claim %d: %+v %v", rid, r, err)
	}
	if err := e.store.FinishRun(ctx, aid, rid, api.RunResult{Status: api.StatusSuccess, SnapshotID: strings.Repeat("a", 64), Message: "done"}); err != nil {
		t.Fatal(err)
	}
	// The run is the batch of a split start whose "Run this job only" mark
	// cannot be read (NULL does not scan into a bool); other runs can.
	if _, err := e.pool.Exec(ctx, `ALTER TABLE runs ALTER COLUMN no_chain DROP NOT NULL`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE runs SET batch=id, no_chain=NULL WHERE id=$1`, rid); err != nil {
		t.Fatal(err)
	}
	ids, err := e.store.ChainAfterRun(ctx, rid)
	if err == nil || len(ids) != 0 {
		t.Errorf("chain decided without knowing: ids %v, err %v", ids, err)
	}
	var copies int
	var noChain bool
	if err := e.pool.QueryRow(ctx, `SELECT count(*), bool_and(no_chain) FROM runs WHERE job_id=$1 AND status='queued'`, cp).Scan(&copies, &noChain); err != nil || copies != 1 || !noChain {
		t.Errorf("copy after the split backup: %d queued, no_chain %v, %v", copies, noChain, err)
	}
	var n int
	e.pool.QueryRow(ctx, `SELECT count(*) FROM runs WHERE job_id=$1`, chained).Scan(&n)
	if n != 0 {
		t.Errorf("%d chained runs started", n)
	}
	var msg string
	e.pool.QueryRow(ctx, `SELECT message FROM runs WHERE id=$1`, rid).Scan(&msg)
	if !strings.Contains(msg, "chained after this job were not started") {
		t.Errorf("run message %q", msg)
	}
}
