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

// #90: a files job's VSS mode is chosen in the form, shown again on edit,
// sent to Windows agents of 0.64 or newer, refused with what to do for
// older Windows agents (which would use VSS and its fallback anyway) and
// left out for Linux agents, where it does not apply.
func TestVSSMode(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	target, _ := e.store.CreateTarget(ctx, server.Target{Name: "local", Kind: "local", URL: t.TempDir()})
	enroll := func(host, os, version string) int64 {
		t.Helper()
		token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
		if _, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, version); err != nil {
			t.Fatal(err)
		}
		agents, _ := e.store.ListAgents(ctx)
		id := agents[len(agents)-1].ID
		for _, a := range agents {
			id = max(id, a.ID)
		}
		if err := e.store.TouchAgent(ctx, id, api.PollRequest{Hostname: host, OS: os, Version: version}, ""); err != nil {
			t.Fatal(err)
		}
		return id
	}
	win := enroll("PC-1", "Windows 11 Pro", "0.63.0")
	lin := enroll("srv1", "Ubuntu 24.04", "0.63.0")

	c := newClient(t, e)
	c.login("admin", "admin-pass-123")
	create := func(agentID int64, mode string) int64 {
		t.Helper()
		_, loc, _ := c.do("POST", "/jobs", url.Values{"name": {fmt.Sprintf("docs %d", agentID)}, "agent_id": {fmt.Sprint(agentID)}, "target_id": {fmt.Sprint(target)},
			"kind": {"files"}, "paths": {`C:\Data`}, "vss_mode": {mode}, "sched_kind": {"manual"}})
		var id int64
		if _, err := fmt.Sscanf(loc, "/jobs/%d", &id); err != nil {
			msg, _ := url.QueryUnescape(loc)
			t.Fatalf("create: %s", msg)
		}
		return id
	}
	winJob := create(win, api.VSSRequired)
	linJob := create(lin, api.VSSRequired)
	if j, _ := e.store.GetJob(ctx, winJob); j.Options.VSSMode != api.VSSRequired {
		t.Fatalf("stored mode %q", j.Options.VSSMode)
	}
	if _, loc, _ := c.do("POST", "/jobs", url.Values{"name": {"bad"}, "agent_id": {fmt.Sprint(win)}, "target_id": {fmt.Sprint(target)},
		"kind": {"files"}, "paths": {`C:\Data`}, "vss_mode": {"sometimes"}, "sched_kind": {"manual"}}); !strings.Contains(loc, "err=") {
		t.Errorf("unknown mode accepted: %s", loc)
	}

	_, _, page := c.do("GET", fmt.Sprintf("/jobs/%d/edit", winJob), nil)
	if !strings.Contains(page, `name="vss_mode" value="required" checked`) {
		t.Error("the edit form of the Windows job does not show the mode")
	}
	if _, _, page := c.do("GET", fmt.Sprintf("/jobs/%d/edit", linJob), nil); strings.Contains(page, `name="vss_mode"`) {
		t.Error("the edit form of the Linux job offers the VSS mode")
	}
	if _, _, page := c.do("GET", fmt.Sprintf("/jobs/%d", winJob), nil); !strings.Contains(page, "the backup fails when no VSS snapshot can be made") {
		t.Error("the job page does not show the mode")
	}

	apiRun := func(jobID, agentID int64) (*api.Run, error) {
		t.Helper()
		rid, err := e.store.QueueBackup(ctx, jobID, "manual")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.ClaimRun(ctx, agentID); err != nil {
			t.Fatal(err)
		}
		defer e.store.FinishRun(ctx, agentID, rid, api.RunResult{Status: api.StatusSuccess})
		return e.srv.APIRun(ctx, rid)
	}
	// Windows 0.63: refused with what to do.
	if _, err := apiRun(winJob, win); err == nil || !strings.Contains(err.Error(), "cannot require VSS snapshots yet; update it to 0.64.0") {
		t.Errorf("old Windows agent: %v", err)
	}
	// Linux: the mode does not apply, the backup runs as before.
	if ar, err := apiRun(linJob, lin); err != nil || ar.VSSMode != "" {
		t.Errorf("Linux agent: %v %q", err, ar.VSSMode)
	}
	// Windows 0.64: the agent gets the mode; Disabled after an edit.
	if err := e.store.TouchAgent(ctx, win, api.PollRequest{Version: "0.64.0"}, ""); err != nil {
		t.Fatal(err)
	}
	if ar, err := apiRun(winJob, win); err != nil || ar.VSSMode != api.VSSRequired {
		t.Errorf("new Windows agent: %v %+v", err, ar)
	}
	c.do("POST", fmt.Sprintf("/jobs/%d/edit", winJob), url.Values{"name": {"docs"}, "paths": {`C:\Data`}, "vss_mode": {api.VSSDisabled}, "sched_kind": {"manual"}})
	if ar, err := apiRun(winJob, win); err != nil || ar.VSSMode != api.VSSDisabled {
		t.Errorf("after the edit: %v %+v", err, ar)
	}
	// Automatic sends nothing: any agent version.
	c.do("POST", fmt.Sprintf("/jobs/%d/edit", winJob), url.Values{"name": {"docs"}, "paths": {`C:\Data`}, "vss_mode": {""}, "sched_kind": {"manual"}})
	if err := e.store.TouchAgent(ctx, win, api.PollRequest{Version: "0.50.0"}, ""); err != nil {
		t.Fatal(err)
	}
	if ar, err := apiRun(winJob, win); err != nil || ar.VSSMode != "" {
		t.Errorf("automatic: %v %+v", err, ar)
	}
}
