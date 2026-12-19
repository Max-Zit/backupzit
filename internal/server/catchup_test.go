package server_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// #91: a backup cut off because its machine went away is queued once more
// when the job asks for it; not without the option, not a second time, and
// not when the next scheduled backup is near.
func TestInterruptedBackupIsRepeated(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	admin := newClient(t, e)
	if !admin.login("admin", "admin-pass-123") {
		t.Fatal("login")
	}
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	cfg, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "0.63.0")
	if err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	poll := func() *api.Run {
		t.Helper()
		b, _ := json.Marshal(api.PollRequest{Hostname: "laptop", OS: "Windows", Arch: "amd64", Version: "0.63.0"})
		hr, _ := http.NewRequest("POST", e.ts.URL+api.PathPoll, bytes.NewReader(b))
		hr.Header.Set("Authorization", "Bearer "+cfg.AgentUUID+":"+cfg.Secret)
		resp, err := e.ts.Client().Do(hr)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var pr api.PollResponse
		_ = json.NewDecoder(resp.Body).Decode(&pr)
		return pr.Run
	}
	poll()
	target, _ := e.store.CreateTarget(ctx, server.Target{Name: "local", Kind: "local", URL: t.TempDir()})
	src := `C:\Users`
	jobID, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobFiles, AgentID: agents[0].ID, TargetID: target, Name: "laptop", Paths: []string{src}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	// cutOff hands a queued run to the agent, which then goes silent; the
	// scheduler fails it as interrupted. It returns the run queued after it.
	cutOff := func(id int64) *server.Run {
		t.Helper()
		sched := server.NewScheduler(e.store, slog.New(slog.NewTextHandler(io.Discard, nil)))
		sched.StaleAfter = time.Millisecond
		if run := poll(); run == nil || run.ID != id {
			t.Fatalf("the agent did not get run %d: %+v", id, run)
		}
		time.Sleep(50 * time.Millisecond)
		sched.Tick(ctx, time.Now())
		if r, _ := e.store.GetRun(ctx, id); r.Status != api.StatusFailed {
			t.Fatalf("run %d not failed as interrupted: %s %q", id, r.Status, r.Message)
		}
		runs, _ := e.store.ListRuns(ctx, server.RunFilter{JobID: jobID})
		for i := range runs {
			if runs[i].JobID != nil && *runs[i].JobID == jobID && runs[i].Status == api.StatusQueued {
				return &runs[i]
			}
		}
		return nil
	}

	// Without the option the job waits for its next scheduled time.
	id, _ := e.store.QueueBackup(ctx, jobID, "schedule")
	if next := cutOff(id); next != nil {
		t.Fatalf("repeated without the option: %+v", next)
	}

	// The form switches it on.
	// Its retention is shorter than the stored one: the password (0.78 S3).
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/jobs/%d/edit", jobID), url.Values{"name": {"laptop"}, "paths": {src}, "sched_kind": {"manual"}, "keep_last": {"5"}, "catch_up": {"on"}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("edit: %s", loc)
	}
	if j, _ := e.store.GetJob(ctx, jobID); !j.Options.CatchUp {
		t.Fatal("option not stored")
	}
	if _, _, page := admin.do("GET", fmt.Sprintf("/jobs/%d/edit", jobID), nil); !strings.Contains(page, `name="catch_up" checked`) {
		t.Error("edit form does not show the option as on")
	}
	id, _ = e.store.QueueBackup(ctx, jobID, "schedule")
	next := cutOff(id)
	if next == nil || next.Trigger != "catch-up" {
		t.Fatalf("interrupted backup not repeated: %+v", next)
	}
	// The repetition, cut off as well, is not repeated again.
	if again := cutOff(next.ID); again != nil {
		t.Fatalf("repetition repeated: %+v", again)
	}

	// Not when the next scheduled backup is within the hour anyway.
	j, _ := e.store.GetJob(ctx, jobID)
	j.Schedule = server.Schedule{Kind: server.SchedDaily, Times: []string{time.Now().Add(30 * time.Minute).Format("15:04")}}.Encode()
	if err := e.store.UpdateJob(ctx, j); err != nil {
		t.Fatal(err)
	}
	id, _ = e.store.QueueBackup(ctx, jobID, "manual")
	if next := cutOff(id); next != nil {
		t.Fatalf("repeated although the next backup is near: %+v", next)
	}

	// The agent itself stopped (shutdown, reboot, service stop) and reports
	// the run as failed with its message (lab test of 0.64: the most common
	// case was not repeated).
	j.Schedule = server.Schedule{Kind: server.SchedManual}.Encode()
	if err := e.store.UpdateJob(ctx, j); err != nil {
		t.Fatal(err)
	}
	stopped := func(id int64) *server.Run {
		t.Helper()
		if run := poll(); run == nil || run.ID != id {
			t.Fatalf("the agent did not get run %d: %+v", id, run)
		}
		b, _ := json.Marshal(api.RunResult{Status: api.StatusFailed, Message: api.AgentStoppedMessage})
		hr, _ := http.NewRequest("POST", fmt.Sprintf("%s%s%d/finish", e.ts.URL, api.PathRunsPrefix, id), bytes.NewReader(b))
		hr.Header.Set("Authorization", "Bearer "+cfg.AgentUUID+":"+cfg.Secret)
		resp, err := e.ts.Client().Do(hr)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		runs, _ := e.store.ListRuns(ctx, server.RunFilter{JobID: jobID})
		for i := range runs {
			if runs[i].JobID != nil && *runs[i].JobID == jobID && runs[i].Status == api.StatusQueued {
				return &runs[i]
			}
		}
		return nil
	}
	id, _ = e.store.QueueBackup(ctx, jobID, "manual")
	next = stopped(id)
	if next == nil || next.Trigger != "catch-up" {
		t.Fatalf("backup of a stopped agent not repeated: %+v", next)
	}
	if again := stopped(next.ID); again != nil {
		t.Fatalf("repetition of a stopped agent repeated: %+v", again)
	}

	// 0.78 F1: a backup a user cancelled, or its time limit stopped, is not
	// repeated, even when the agent's service ended before it confirmed the
	// stop and it reports the run as stopped.
	for _, by := range []string{"admin", ""} {
		id, _ = e.store.QueueBackup(ctx, jobID, "manual")
		if run := poll(); run == nil || run.ID != id {
			t.Fatalf("the agent did not get run %d: %+v", id, run)
		}
		if _, err := e.store.CancelRun(ctx, id, by, "Cancelled"); err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(api.RunResult{Status: api.StatusFailed, Message: api.AgentStoppedMessage})
		hr, _ := http.NewRequest("POST", fmt.Sprintf("%s%s%d/finish", e.ts.URL, api.PathRunsPrefix, id), bytes.NewReader(b))
		hr.Header.Set("Authorization", "Bearer "+cfg.AgentUUID+":"+cfg.Secret)
		resp, err := e.ts.Client().Do(hr)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if r, _ := e.store.GetRun(ctx, id); r.Status == api.StatusRunning {
			t.Fatalf("run %d still running", id)
		}
		runs, _ := e.store.ListRuns(ctx, server.RunFilter{JobID: jobID})
		for _, r := range runs {
			if r.JobID != nil && *r.JobID == jobID && r.Status == api.StatusQueued {
				t.Fatalf("stopped run (by %q) repeated: %+v", by, r)
			}
		}
	}
}

// #91: also a backup the agent forgot because it was restarted in the
// middle of it is repeated, once, when the job asks for it.
func TestRestartedAgentsBackupIsRepeated(t *testing.T) {
	x := newRemoveEnv(t, "0.52.0")
	ctx := x.e.ctx
	jobs, err := x.e.store.ListJobs(ctx)
	if err != nil || len(jobs) == 0 {
		t.Fatal("no job", err)
	}
	j := jobs[0]
	j.Options.CatchUp = true
	if err := x.e.store.UpdateJob(ctx, j); err != nil {
		t.Fatal(err)
	}
	poll := func(req api.PollRequest) api.PollResponse {
		t.Helper()
		req.Hostname, req.OS, req.Arch, req.Version = "PC-17", "Windows 11", "amd64", "0.52.0"
		req.ReportsRuns = true
		var resp api.PollResponse
		if code := x.call("POST", api.PathPoll, req, &resp); code != 200 {
			t.Fatalf("poll: %d", code)
		}
		return resp
	}
	defer server.SetOrphanGrace(server.SetOrphanGrace(0))
	id, err := x.e.store.QueueBackup(ctx, j.ID, "schedule")
	if err != nil {
		t.Fatal(err)
	}
	if resp := poll(api.PollRequest{}); resp.Run == nil || resp.Run.ID != id {
		t.Fatalf("run %d not handed out: %+v", id, resp.Run)
	}
	// Restarted: it knows no runs. The answer may already hand out the
	// repetition.
	resp := poll(api.PollRequest{})
	if r, _ := x.e.store.GetRun(ctx, id); r.Status != api.StatusFailed {
		t.Fatalf("orphaned run: %s %q", r.Status, r.Message)
	}
	var again *server.Run
	runs, _ := x.e.store.ListRuns(ctx, server.RunFilter{JobID: j.ID})
	for i := range runs {
		if runs[i].ID != id && runs[i].Trigger == "catch-up" {
			again = &runs[i]
		}
	}
	if again == nil {
		t.Fatalf("not repeated (poll answer %+v)", resp.Run)
	}
}

// A copy that runs after each backup of its source is not repeated while the
// source's retention is paused after a suspicious backup: like the copies
// after a backup (QueueCopiesAfter), the repetition must not take a
// ransomware run to the off-site copy before someone checked the machine.
func TestInterruptedCopyWaitsForTheRetentionHold(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "0.64.0"); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	t1, _ := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	t2, _ := e.store.CreateTarget(ctx, server.Target{Name: "offsite", Kind: "local", URL: t.TempDir()})
	src, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobFiles, AgentID: agents[0].ID, TargetID: t1, Name: "src", Paths: []string{"/srv"}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	cj, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobCopy, AgentID: agents[0].ID, TargetID: t2, Name: "copy", SourceJobID: &src,
		Enabled: true, Schedule: `{"kind":"after"}`, Options: server.JobOptions{CatchUp: true}})
	if err != nil {
		t.Fatal(err)
	}
	failedCopy := func() int64 {
		t.Helper()
		var id int64
		if err := e.pool.QueryRow(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, status, finished_at, repo_url)
			VALUES($1,$2,'copy','after','failed',now(),'local:/x') RETURNING id`, agents[0].ID, cj).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	e.pool.Exec(ctx, `UPDATE jobs SET retention_hold=true WHERE id=$1`, src)
	if id, err := e.store.CatchUpInterrupted(ctx, failedCopy(), time.Now()); err != nil || id != 0 {
		t.Fatalf("source on hold: queued run %d, err %v", id, err)
	}
	e.pool.Exec(ctx, `UPDATE jobs SET retention_hold=false WHERE id=$1`, src)
	if id, err := e.store.CatchUpInterrupted(ctx, failedCopy(), time.Now()); err != nil || id == 0 {
		t.Fatalf("no hold: queued run %d, err %v", id, err)
	}
}
