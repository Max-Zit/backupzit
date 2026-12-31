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
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// #224: scheduled data checks start only on the chosen days and hours, one
// per storage at a time, and one that could not start waits for the next time.
func TestCheckWindow(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	nas, _ := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	other, _ := e.store.CreateTarget(ctx, server.Target{Name: "other", Kind: "local", URL: t.TempDir()})
	// Saturday 2 January 2027, 23:00.
	sat := time.Date(2027, 1, 2, 23, 0, 0, 0, time.Local)
	type pc struct{ agent, job int64 }
	var pcs []pc
	for i, target := range []int64{nas, nas, nas, other} {
		token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
		if _, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "0.87.0"); err != nil {
			t.Fatal(err)
		}
		agents, _ := e.store.ListAgents(ctx)
		var id int64
		for _, a := range agents {
			id = max(id, a.ID)
		}
		job, err := e.store.CreateJob(ctx, server.Job{AgentID: id, TargetID: target, Name: fmt.Sprintf("pc%d", i), Paths: []string{"/data"}, Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.pool.Exec(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, status, repo_url, target_id, snapshot_id, queued_at, started_at, finished_at)
			VALUES ($1,$2,'backup','manual','success',$3,$4,'aa',$5,$5,$5)`, id, job, fmt.Sprintf("repo-%d", i), target, sat.AddDate(0, -3, i)); err != nil {
			t.Fatal(err)
		}
		pcs = append(pcs, pc{id, job})
	}
	seen := func(at time.Time, except int64) {
		if _, err := e.pool.Exec(ctx, `UPDATE agents SET last_seen_at=CASE WHEN id=$2 THEN $1::timestamptz - interval '1 day' ELSE $1::timestamptz END`, at, except); err != nil {
			t.Fatal(err)
		}
	}
	checks := func(status string) (jobs []int64) {
		runs, _ := e.store.ListRuns(ctx, server.RunFilter{Limit: 200})
		for _, r := range runs {
			if r.Kind == api.KindRepoCheck && r.Status == status {
				jobs = append(jobs, *r.JobID)
			}
		}
		return jobs
	}
	form := func(v url.Values) string {
		f := url.Values{"enabled": {""}, "every": {"weekly"}, "files": {"10"}, "max_mb": {"100"}, "blocks": {"100"}, "boot_minutes": {"5"}, "check_every": {"monthly"}, "reauth_password": {"admin-pass-123"}}
		for k, x := range v {
			f[k] = x
		}
		_, loc, _ := admin.do("POST", "/settings/tests", f)
		return loc
	}
	if loc := form(url.Values{"check_window_form": {"1"}, "check_window": {"on"}, "check_from": {"22"}, "check_to": {"6"}}); !strings.Contains(loc, "err=") {
		t.Fatalf("window without a day accepted: %s", loc)
	}
	if loc := form(url.Values{"check_window_form": {"1"}, "check_window": {"on"}, "check_from": {"22"}, "check_to": {"6"}, "check_days": {"6"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("save: %s", loc)
	}
	// A form of an older page (or a script) without the window keeps it.
	if loc := form(nil); !strings.Contains(loc, "msg=") {
		t.Fatalf("save: %s", loc)
	}
	_, _, page := admin.do("GET", "/settings/tests", nil)
	if !strings.Contains(page, `name="check_window" checked`) || !strings.Contains(page, `name="check_days" value="6" checked`) || strings.Contains(page, `name="check_days" value="0" checked`) {
		t.Fatal("the page does not show the saved window")
	}

	sched := server.NewScheduler(e.store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	tick := func(at time.Time, off int64) { seen(at, off); sched.Tick(ctx, at) }
	tick(sat.Add(-2*time.Hour), 0)
	if n := checks("queued"); len(n) != 0 {
		t.Fatalf("outside the hours: %v", n)
	}
	// The first computer is off: it does not hold up the others.
	tick(sat, pcs[0].agent)
	tick(sat.Add(time.Minute), pcs[0].agent)
	q := checks("queued")
	if len(q) != 2 || q[0] == q[1] {
		t.Fatalf("one check per storage expected: %v", q)
	}
	for _, j := range q {
		if j == pcs[0].job {
			t.Error("a check was queued for a computer that is off")
		}
	}
	// One finishes: the next of the same storage follows.
	if _, err := e.pool.Exec(ctx, `UPDATE runs SET status='success', started_at=queued_at, finished_at=queued_at WHERE kind='repo-check' AND target_id=$1`, nas); err != nil {
		t.Fatal(err)
	}
	tick(sat.Add(2*time.Minute), 0)
	if q := checks("queued"); len(q) != 2 {
		t.Fatalf("the next check did not follow: %v", q)
	}
	// Morning: what is still queued is cancelled, a running one goes on.
	if _, err := e.pool.Exec(ctx, `UPDATE runs SET status='running', started_at=now() WHERE kind='repo-check' AND status='queued' AND target_id=$1`, other); err != nil {
		t.Fatal(err)
	}
	tick(sat.Add(7*time.Hour), 0)
	if q, r := checks("queued"), checks("running"); len(q) != 0 || len(r) != 1 {
		t.Fatalf("after the hours: queued %v, running %v", q, r)
	}
	// A week later the cancelled one is due again.
	tick(sat.AddDate(0, 0, 7), 0)
	if q := checks("queued"); len(q) != 1 {
		t.Fatalf("the cancelled check did not come back: %v", q)
	}
	// Started by hand it does not wait and is not cancelled.
	if _, err := e.pool.Exec(ctx, `UPDATE runs SET status='success', finished_at=now() WHERE kind='repo-check'`); err != nil {
		t.Fatal(err)
	}
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/jobs/%d/check", pcs[0].job), nil); !strings.Contains(loc, "/runs/") {
		t.Fatalf("check by hand: %s", loc)
	}
	tick(sat.AddDate(0, 0, 8).Add(12*time.Hour), 0)
	if q := checks("queued"); len(q) != 1 || q[0] != pcs[0].job {
		t.Fatalf("the check started by hand: %v", q)
	}

	// A job whose backup window never meets the hours is named on the page.
	if _, err := e.pool.Exec(ctx, `UPDATE jobs SET options=options || '{"window":true,"window_from":8,"window_to":16}'::jsonb WHERE id=$1`, pcs[1].job); err != nil {
		t.Fatal(err)
	}
	if _, _, page := admin.do("GET", "/settings/tests", nil); !strings.Contains(page, fmt.Sprintf(`<a href="/jobs/%d">pc1</a>`, pcs[1].job)) {
		t.Error("the job that is never checked is not named")
	}
}

// A restore test that waited until its backup was removed takes the newest
// one instead of failing.
func TestRestoreTestTakesNewestBackup(t *testing.T) {
	x := newRemoveEnv(t, "0.87.0")
	ctx := x.e.ctx
	jobs, _ := x.e.store.ListJobs(ctx)
	id, err := x.e.store.QueueRestoreTest(ctx, jobs[0].ID, "manual")
	if err != nil {
		t.Fatal(err)
	}
	var old string
	if err := x.e.pool.QueryRow(ctx, `SELECT snapshot_id FROM runs WHERE id=$1`, id).Scan(&old); err != nil {
		t.Fatal(err)
	}
	if _, err := x.e.pool.Exec(ctx, `UPDATE runs SET expired=true WHERE job_id=$1 AND kind='backup' AND snapshot_id=$2`, jobs[0].ID, old); err != nil {
		t.Fatal(err)
	}
	ar, err := x.e.srv.APIRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if ar.SnapshotID == old || ar.SnapshotID == "" {
		t.Errorf("the test still reads the removed backup %q", ar.SnapshotID)
	}
	if _, err := x.e.pool.Exec(ctx, `UPDATE runs SET expired=true WHERE job_id=$1 AND kind='backup'`, jobs[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := x.e.srv.APIRun(ctx, id); err == nil || !strings.Contains(err.Error(), "retention") {
		t.Errorf("no backup left: %v", err)
	}
}

// #223: the first backup of a job has no earlier one to estimate from: the
// agent is asked to count, and the page says why there is no percentage.
func TestFirstBackupPercentage(t *testing.T) {
	x := newRemoveEnv(t, "0.87.0")
	ctx := x.e.ctx
	jobs, _ := x.e.store.ListJobs(ctx)
	run := func() (int64, *api.Run) {
		id, _ := x.e.store.QueueBackup(ctx, jobs[0].ID, "manual")
		if r, err := x.e.store.ClaimRun(ctx, x.agentID); err != nil || r == nil {
			t.Fatalf("claim: %v %v", r, err)
		}
		ar, err := x.e.srv.APIRun(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return id, ar
	}
	show := func(id int64, p api.RunProgress) string {
		p.RunID = id
		x.call("POST", api.PathPoll, api.PollRequest{Hostname: "PC-17", OS: "Windows 11", Arch: "amd64", Version: "0.87.0", Running: 1, Progress: []api.RunProgress{p}}, nil)
		_, _, body := x.admin.do("GET", "/runs", nil)
		return body
	}
	id, ar := run()
	if ar.CountSource {
		t.Error("counting although there is an earlier backup")
	}
	if b := show(id, api.RunProgress{Done: 1 << 40, Files: 1000, Scanned: 1 << 40}); !strings.Contains(b, "there is already more than in the last backup") {
		t.Error("no reason for a backup that outgrew the last one")
	}
	x.e.store.FinishRun(ctx, x.agentID, id, api.RunResult{Status: api.StatusFailed})
	if _, err := x.e.pool.Exec(ctx, `UPDATE runs SET stats=NULL`); err != nil {
		t.Fatal(err)
	}
	id, ar = run()
	if !ar.CountSource {
		t.Error("the first backup is not counted")
	}
	if b := show(id, api.RunProgress{Done: 1 << 20, Files: 10, Scanned: 1 << 20}); !strings.Contains(b, "the files are being counted") {
		t.Error("the page does not say that the files are being counted")
	}
	if b := show(id, api.RunProgress{Done: 1 << 20, Files: 10, Scanned: 1 << 20, FilesAll: 40, SizeAll: 4 << 20}); !strings.Contains(b, `value="25"`) || strings.Contains(b, "being counted") {
		t.Error("no percentage after counting")
	}
}
