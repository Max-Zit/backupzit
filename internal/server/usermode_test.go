package server_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// #161: a Linux agent run without root reports user mode. The console then
// creates no jobs it cannot run (also through job groups), queues no such
// backups or restores (also through the REST API), fails a run queued
// before instead of handing it out, and shows the agent as "Linux — user
// mode". Installed as root again, the agent gets everything back.
func TestUserModeAgent(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	target, _ := e.store.CreateTarget(ctx, server.Target{Name: "local", Kind: "local", URL: t.TempDir()})
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	const host, osName = "seedbox", "Ubuntu 24.04.1 LTS"
	creds, err := e.store.EnrollAgent(ctx, api.EnrollRequest{Token: token, Hostname: host, OS: osName, Arch: "amd64", Version: "0.76.0", UserMode: true})
	if err != nil {
		t.Fatal(err)
	}
	poll := func(userMode bool) api.PollResponse {
		t.Helper()
		b, _ := json.Marshal(api.PollRequest{Hostname: host, OS: osName, Arch: "amd64", Version: "0.76.0", UserMode: userMode, Parallel: true, ReportsRuns: true})
		req, _ := http.NewRequest("POST", e.ts.URL+api.PathPoll, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+creds.AgentUUID+":"+creds.Secret)
		resp, err := e.ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out api.PollResponse
		if resp.StatusCode != 200 || json.NewDecoder(resp.Body).Decode(&out) != nil {
			t.Fatalf("poll: %d", resp.StatusCode)
		}
		return out
	}
	var id int64
	agents, _ := e.store.ListAgents(ctx)
	for _, a := range agents {
		if a.Hostname == host {
			id = a.ID
			if !a.UserMode {
				t.Fatal("user mode of the enrollment not stored")
			}
		}
	}
	poll(true)

	// Jobs: files yes, Linux system and disk image no.
	files, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobFiles, AgentID: id, TargetID: target, Name: "home", Paths: []string{"/home/u"}, Schedule: "", Enabled: true})
	if err != nil {
		t.Fatalf("files job: %v", err)
	}
	disk := 0
	for _, j := range []server.Job{
		{Kind: server.JobSystem, AgentID: id, TargetID: target, Name: "system", Schedule: ""},
		{Kind: server.JobImage, AgentID: id, TargetID: target, Name: "image", ImageDisk: &disk, Schedule: ""},
	} {
		if _, err := e.store.CreateJob(ctx, j); err == nil || !strings.Contains(err.Error(), "user mode") {
			t.Errorf("%s job: %v", j.Kind, err)
		}
	}

	// Job groups: a member of the files group, none of the system group;
	// the group page says why.
	fg, _ := e.store.CreateJobGroup(ctx, server.JobGroup{Kind: server.JobFiles, Name: "all linux", Scope: server.GroupLinux, TargetID: target, Paths: []string{"/home"}, Schedule: ""})
	sg, _ := e.store.CreateJobGroup(ctx, server.JobGroup{Kind: server.JobSystem, Name: "linux systems", Scope: server.GroupLinux, TargetID: target, Schedule: ""})
	if err := e.store.SyncGroups(ctx); err != nil {
		t.Fatal(err)
	}
	members := func(gid int64) int {
		jobs, _ := e.store.ListJobs(ctx)
		n := 0
		for _, j := range jobs {
			if j.GroupID != nil && *j.GroupID == gid {
				n++
			}
		}
		return n
	}
	if members(fg) != 1 || members(sg) != 0 {
		t.Fatalf("group members: files %d, system %d", members(fg), members(sg))
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	if _, _, b := admin.do("GET", fmt.Sprintf("/job-groups/%d", sg), nil); !strings.Contains(b, "user mode") {
		t.Error("the group page does not say why the agent is left out")
	}

	// Pages: the agent shows as Linux — user mode; the job form limits it.
	if _, _, b := admin.do("GET", "/agents", nil); !strings.Contains(b, "Linux — user mode") {
		t.Error("agents page without user mode")
	}
	if _, _, b := admin.do("GET", fmt.Sprint("/agents/", id), nil); !strings.Contains(b, `id="usermode"`) {
		t.Error("agent page without the user mode note")
	}
	if _, _, b := admin.do("GET", "/jobs/new", nil); !strings.Contains(b, "data-usermode") {
		t.Error("job form does not mark the agent")
	}

	// The REST API reports it.
	op := apiToken(t, admin, "operator")
	if _, b := apiCall(t, e, op, "GET", fmt.Sprint("/api/v1/agents/", id)); !strings.Contains(b, `"user_mode":true`) {
		t.Errorf("API: %s", b)
	}

	// Installed as root again: a Linux system job, queued.
	poll(false)
	if a, _ := e.store.GetAgent(ctx, id); a.UserMode {
		t.Fatal("user mode kept after a poll without it")
	}
	sys, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobSystem, AgentID: id, TargetID: target, Name: "system", Schedule: ""})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.SyncGroups(ctx); err != nil {
		t.Fatal(err)
	}
	if members(sg) != 1 {
		t.Fatalf("a root agent got no member of the system group")
	}
	queued, err := e.store.QueueBackup(ctx, sys, "manual")
	if err != nil {
		t.Fatal(err)
	}
	// Back in user mode before the run went out: it fails with the reason
	// and does not go to the agent.
	if r := poll(true); r.Run != nil {
		t.Fatalf("run %d (%s) handed to an agent in user mode", r.Run.ID, r.Run.Kind)
	}
	run, _ := e.store.GetRun(ctx, queued)
	if run.Status != "failed" || !strings.Contains(run.Message, "user mode") {
		t.Errorf("queued system backup: %s %q", run.Status, run.Message)
	}
	// Starting it now is refused at once, also through the REST API.
	if _, err := e.store.QueueBackup(ctx, sys, "manual"); err == nil || !strings.Contains(err.Error(), "user mode") {
		t.Errorf("system backup queued for an agent in user mode: %v", err)
	}
	if code, b := apiCall(t, e, op, "POST", fmt.Sprintf("/api/v1/jobs/%d/run", sys)); code < 400 || !strings.Contains(b, "user mode") {
		t.Errorf("API run: %d %s", code, b)
	}
	// The files job still runs.
	if _, err := e.store.QueueBackup(ctx, files, "manual"); err != nil {
		t.Errorf("files backup: %v", err)
	}
	if r := poll(true); r.Run == nil || r.Run.Kind != api.KindBackup {
		t.Errorf("files backup not handed out: %+v", r.Run)
	}
	// 0.76 L5: the system group keeps the member it has (no delete on one
	// report of user mode); back as root, the agent has the same job again,
	// not a new one.
	memberID := func() int64 {
		jobs, _ := e.store.ListJobs(ctx)
		for _, j := range jobs {
			if j.GroupID != nil && *j.GroupID == sg {
				return j.ID
			}
		}
		return 0
	}
	before := memberID()
	if err := e.store.SyncGroups(ctx); err != nil {
		t.Fatal(err)
	}
	if members(sg) != 1 || memberID() != before {
		t.Errorf("the system group deleted the member of the agent in user mode: %d members, job %d (was %d)", members(sg), memberID(), before)
	}
	// Its runs are refused while the agent lacks root.
	if _, err := e.store.QueueBackup(ctx, before, "manual"); err == nil || !strings.Contains(err.Error(), "user mode") {
		t.Errorf("member backup queued for an agent in user mode: %v", err)
	}
	if _, _, b := admin.do("GET", fmt.Sprintf("/job-groups/%d", sg), nil); !strings.Contains(b, fmt.Sprintf("/jobs/%d", before)) {
		t.Error("the group page does not list the kept member")
	}
	poll(false)
	if err := e.store.SyncGroups(ctx); err != nil {
		t.Fatal(err)
	}
	if members(sg) != 1 || memberID() != before {
		t.Errorf("back as root: %d members, job %d (was %d)", members(sg), memberID(), before)
	}
}
