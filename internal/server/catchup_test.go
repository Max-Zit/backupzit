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
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/jobs/%d/edit", jobID), url.Values{"name": {"laptop"}, "paths": {src}, "sched_kind": {"manual"}, "keep_last": {"5"}, "catch_up": {"on"}}); !strings.Contains(loc, "msg=") {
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
