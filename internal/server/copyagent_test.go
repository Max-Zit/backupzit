package server_test

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
	"github.com/max-zit/backupzit/internal/testutil"
)

// #82: a copy job can be run by another agent than the source job's (e.g.
// the agent on the BackupZit server). The run reads the SOURCE agent's
// repository with the source storage's credentials and writes the same
// repository as before on the destination; the choice is audited, shown
// on the job page and in the list, can be changed on network storage but
// not on a disk of an agent's computer, and restores of the copies suggest
// the source job's agent. Removing the agent that copies deletes the copy
// job and keeps the copies' history.
func TestCopyJobAgentThatCopies(t *testing.T) {
	e := setup(t)
	defer server.UseConsoleHost("console-elsewhere")()
	ctx := e.ctx
	s3, err := testutil.StartS3Server("backups")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s3.Close)
	primary, err := e.store.CreateTarget(ctx, server.Target{Name: "primary", Kind: "s3", URL: "s3://" + s3.Host + "/backups/primary?tls=false", S3AccessKey: "AK1", S3SecretKey: "SK1"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := e.store.CreateTarget(ctx, server.Target{Name: "second", Kind: "s3", URL: "s3://" + s3.Host + "/backups/second?tls=false", S3AccessKey: "AK2", S3SecretKey: "SK2"})
	if err != nil {
		t.Fatal(err)
	}
	usb, err := e.store.CreateTarget(ctx, server.Target{Name: "usb", Kind: "local", URL: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	enroll := func(host string) server.Agent {
		t.Helper()
		token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
		if _, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "0.62.0"); err != nil {
			t.Fatal(err)
		}
		agents, _ := e.store.ListAgents(ctx)
		var newest server.Agent
		for _, a := range agents {
			if a.ID > newest.ID {
				newest = a
			}
		}
		if err := e.store.TouchAgent(ctx, newest.ID, api.PollRequest{Hostname: host, OS: "Debian GNU/Linux 13"}, ""); err != nil {
			t.Fatal(err)
		}
		a, _ := e.store.GetAgent(ctx, newest.ID)
		return a
	}
	pc, srv := enroll("pc-17"), enroll("backup-server")
	srcJob, err := e.store.CreateJob(ctx, server.Job{AgentID: pc.ID, TargetID: primary, Name: "pc files", Paths: []string{"/home"}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	c := newClient(t, e)
	c.login("admin", "admin-pass-123")
	create := func(name string, target int64, copyAgent int64) (int64, string) {
		t.Helper()
		_, loc, _ := c.do("POST", "/jobs", url.Values{"name": {name}, "kind": {"copy"}, "source_job": {fmt.Sprint(srcJob)}, "target_id": {fmt.Sprint(target)},
			"copy_agent": {fmt.Sprint(copyAgent)}, "sched_kind": {"after"}})
		var id int64
		if _, err := fmt.Sscanf(loc, "/jobs/%d", &id); err != nil {
			msg, _ := url.QueryUnescape(loc)
			return 0, msg
		}
		return id, ""
	}
	copyJob, msg := create("pc off-site", second, srv.ID)
	if copyJob == 0 {
		t.Fatalf("create: %s", msg)
	}
	j, _ := e.store.GetJob(ctx, copyJob)
	if j.AgentID != srv.ID || j.Options.CopyAgentID != srv.ID {
		t.Fatalf("copy job agent %d, option %d", j.AgentID, j.Options.CopyAgentID)
	}
	if !auditHas(t, e, "job.create", "copied by backup-server") {
		t.Error("the choice is not in the audit log")
	}

	// The run is the server's; it reads the PC's repository with the
	// primary storage's credentials and writes the PC's repository on the
	// second storage.
	rid, err := e.store.QueueBackup(ctx, copyJob, "manual")
	if err != nil {
		t.Fatal(err)
	}
	run, err := e.store.ClaimRun(ctx, srv.ID)
	if err != nil || run == nil || run.ID != rid {
		t.Fatalf("the server agent did not get the copy: %+v %v", run, err)
	}
	ar, err := e.srv.APIRun(ctx, rid)
	if err != nil {
		t.Fatal(err)
	}
	if ar.Source == nil || !strings.HasSuffix(strings.Split(ar.Source.URL, "?")[0], "/primary/"+pc.RepoDir) || ar.Source.S3AccessKey != "AK1" {
		t.Errorf("source: %+v", ar.Source)
	}
	if !strings.HasSuffix(strings.Split(ar.Repository.URL, "?")[0], "/second/"+pc.RepoDir) || ar.Repository.S3AccessKey != "AK2" {
		t.Errorf("destination: %+v", ar.Repository)
	}
	if strings.Contains(ar.Source.URL, srv.RepoDir) || strings.Contains(ar.Repository.URL, srv.RepoDir) {
		t.Error("the copy uses the repository of the agent that copies")
	}
	if ar.SourceTag != fmt.Sprintf("job:%d", srcJob) {
		t.Errorf("source tag %q", ar.SourceTag)
	}
	snap := strings.Repeat("ab", 32)
	if err := e.store.FinishRun(ctx, srv.ID, rid, api.RunResult{Status: api.StatusSuccess, SnapshotID: snap}); err != nil {
		t.Fatal(err)
	}

	// Pages: the job names the agent that copies, the list marks it, and a
	// restore of the copy suggests the PC.
	if _, _, page := c.do("GET", fmt.Sprintf("/jobs/%d", copyJob), nil); !strings.Contains(page, "Agent that copies") || !strings.Contains(page, "backup-server") {
		t.Error("the job page does not name the agent that copies")
	}
	if _, _, page := c.do("GET", "/jobs/new", nil); !strings.Contains(page, "(copies)") {
		t.Error("the job list does not mark the agent that copies")
	}
	if _, _, page := c.do("GET", fmt.Sprintf("/runs/%d", rid), nil); !strings.Contains(page, fmt.Sprintf(`<option value="%d" selected>`, pc.ID)) {
		t.Error("a restore of the copy does not suggest the source job's agent")
	}
	// The REST API without agent_id takes the same agent as the form.
	tok := apiToken(t, c, "restore")
	if code, out := apiPost(t, e, tok, fmt.Sprintf("/api/v1/runs/%d/restore", rid), `{"target":"/restore","paths":["/home/pc/doc.txt"]}`); code != 200 && code != 202 {
		t.Fatalf("API restore of the copy: %d %s", code, out)
	} else {
		var res struct {
			RunID int64 `json:"run_id"`
		}
		if err := json.Unmarshal([]byte(out), &res); err != nil {
			t.Fatal(err)
		}
		if r, err := e.store.GetRun(ctx, res.RunID); err != nil || r.AgentID != pc.ID {
			t.Errorf("API restore of the copy on agent %d, want the source job's agent %d (%v)", r.AgentID, pc.ID, err)
		}
	}

	// On network storage the agent that copies can change; the
	// repositories stay the same.
	edit := func(id int64, copyAgent int64) string {
		t.Helper()
		_, loc, _ := c.do("POST", fmt.Sprintf("/jobs/%d/edit", id), url.Values{"name": {"copy"}, "copy_agent": {fmt.Sprint(copyAgent)}, "sched_kind": {"after"}})
		msg, _ := url.QueryUnescape(loc)
		return msg
	}
	if msg := edit(copyJob, 0); strings.Contains(msg, "err=") {
		t.Fatalf("back to the source job's agent: %s", msg)
	}
	if j, _ := e.store.GetJob(ctx, copyJob); j.AgentID != pc.ID || j.Options.CopyAgentID != 0 {
		t.Errorf("after the edit: agent %d, option %d", j.AgentID, j.Options.CopyAgentID)
	}
	if !auditHas(t, e, "job.update", "agent that copies: backup-server → the agent of the source job") {
		t.Error("the change is not in the audit log")
	}
	if msg := edit(copyJob, srv.ID); strings.Contains(msg, "err=") {
		t.Fatalf("to the server again: %s", msg)
	}

	// A copy to a disk of the agent's computer keeps its agent.
	usbJob, msg := create("pc to usb", usb, srv.ID)
	if usbJob == 0 {
		t.Fatalf("copy to a disk of the server: %s", msg)
	}
	if msg := edit(usbJob, pc.ID); !strings.Contains(msg, "the copies are on a disk of the agent's computer") {
		t.Errorf("changed the agent of a copy on a disk: %s", msg)
	}
	// Backups on a disk of the PC can only be copied by the PC.
	localSrc, err := e.store.CreateJob(ctx, server.Job{AgentID: pc.ID, TargetID: usb, Name: "pc to its disk", Paths: []string{"/etc"}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	_, loc, _ := c.do("POST", "/jobs", url.Values{"name": {"bad"}, "kind": {"copy"}, "source_job": {fmt.Sprint(localSrc)}, "target_id": {fmt.Sprint(second)},
		"copy_agent": {fmt.Sprint(srv.ID)}, "sched_kind": {"manual"}})
	if m, _ := url.QueryUnescape(loc); !strings.Contains(m, "only that agent can copy them") {
		t.Errorf("a copy of a disk of another computer: %s", m)
	}

	// Removing the server deletes its copy jobs; the copies keep their job.
	if _, _, page := c.do("GET", fmt.Sprintf("/agents/remove/%d", srv.ID), nil); !strings.Contains(page, "These copy jobs are deleted with the agent") {
		t.Error("the remove dialog does not name the copy jobs that go")
	}
	if _, loc, _ := c.do("POST", fmt.Sprintf("/agents/%d/delete", srv.ID), url.Values{}); !strings.Contains(loc, "msg=") {
		t.Fatalf("remove the server: %s", loc)
	}
	if _, err := e.store.GetJob(ctx, copyJob); err == nil {
		t.Error("the copy job of a removed agent is still there")
	}
	if r, _ := e.store.GetRun(ctx, rid); r.JobName == nil || *r.JobName != "copy" {
		t.Errorf("the copy lost its job name: %v", r.JobName)
	}
}
