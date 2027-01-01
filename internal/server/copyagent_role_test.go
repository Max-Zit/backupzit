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
	"github.com/max-zit/backupzit/internal/testutil"
)

// N-1: another agent that copies gets the source storage's credentials and
// recovery key with every run, which an operator (no right to manage storage)
// is not meant to see: only users with that right choose it. An operator's
// copy job keeps the source job's agent, however the request is written.
func TestCopyAgentChoiceNeedsStorageRight(t *testing.T) {
	e := setup(t)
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
	pc, other := enroll("pc-17"), enroll("laptop-of-the-operator")
	srcJob, err := e.store.CreateJob(ctx, server.Job{AgentID: pc.ID, TargetID: primary, Name: "pc files", Paths: []string{"/home"}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.CreateUser(ctx, server.User{Username: "op1", DisplayName: "Op", Role: "operator"}, "operator-pass-123"); err != nil {
		t.Fatal(err)
	}
	op := newClient(t, e)
	op.login("op1", "operator-pass-123")
	op.pw = "operator-pass-123"
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")

	create := func(c *client, name string, copyAgent int64) int64 {
		t.Helper()
		_, loc, _ := c.do("POST", "/jobs", url.Values{"name": {name}, "kind": {"copy"}, "source_job": {fmt.Sprint(srcJob)}, "target_id": {fmt.Sprint(second)},
			"copy_agent": {fmt.Sprint(copyAgent)}, "sched_kind": {"after"}})
		var id int64
		if _, err := fmt.Sscanf(loc, "/jobs/%d", &id); err != nil {
			msg, _ := url.QueryUnescape(loc)
			t.Fatalf("create %s: %s", name, msg)
		}
		return id
	}

	// The operator asks for the other agent: the job stays with the source
	// job's agent.
	opJob := create(op, "operator copy", other.ID)
	j, _ := e.store.GetJob(ctx, opJob)
	if j.AgentID != pc.ID || j.Options.CopyAgentID != 0 {
		t.Errorf("operator's copy job: agent %d (want %d), option %d (want 0)", j.AgentID, pc.ID, j.Options.CopyAgentID)
	}
	// Editing it does not move it either.
	if _, loc, _ := op.do("POST", fmt.Sprintf("/jobs/%d/edit", opJob), url.Values{"name": {"operator copy"}, "copy_agent": {fmt.Sprint(other.ID)}, "sched_kind": {"after"}}); strings.Contains(loc, "err=") {
		t.Logf("edit: %s", loc)
	}
	j, _ = e.store.GetJob(ctx, opJob)
	if j.AgentID != pc.ID || j.Options.CopyAgentID != 0 {
		t.Errorf("after the operator's edit: agent %d (want %d), option %d (want 0)", j.AgentID, pc.ID, j.Options.CopyAgentID)
	}
	// The form tells the operator why there is no choice.
	if _, _, body := op.do("GET", "/jobs/new", nil); strings.Contains(body, `name="copy_agent"`) {
		t.Error("the operator's job form offers the choice of an agent")
	}

	// An administrator can.
	adminJob := create(admin, "admin copy", other.ID)
	j, _ = e.store.GetJob(ctx, adminJob)
	if j.AgentID != other.ID || j.Options.CopyAgentID != other.ID {
		t.Errorf("administrator's copy job: agent %d (want %d), option %d (want %d)", j.AgentID, other.ID, j.Options.CopyAgentID, other.ID)
	}
	// And an operator editing that job leaves the choice as it is.
	if _, loc, _ := op.do("POST", fmt.Sprintf("/jobs/%d/edit", adminJob), url.Values{"name": {"admin copy"}, "copy_agent": {"0"}, "sched_kind": {"after"}}); strings.Contains(loc, "err=") {
		t.Logf("edit: %s", loc)
	}
	j, _ = e.store.GetJob(ctx, adminJob)
	if j.AgentID != other.ID || j.Options.CopyAgentID != other.ID {
		t.Errorf("after the operator's edit of the administrator's job: agent %d, option %d", j.AgentID, j.Options.CopyAgentID)
	}
}
