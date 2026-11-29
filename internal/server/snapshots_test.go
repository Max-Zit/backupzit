package server_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// #90: a files job can require snapshots or turn them off. The form shows
// and keeps the setting, the agent gets it with the run, and an agent too
// old to know it (it would use the default) is refused with a reason.
func TestJobSnapshotSetting(t *testing.T) {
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
	poll := func(version string) *api.Run {
		t.Helper()
		b, _ := json.Marshal(api.PollRequest{Hostname: "pc1", OS: "Windows", Arch: "amd64", Version: version})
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
	poll("0.63.0")
	target, _ := e.store.CreateTarget(ctx, server.Target{Name: "local", Kind: "local", URL: t.TempDir()})
	src := `D:\Daten`
	jobID, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobFiles, AgentID: agents[0].ID, TargetID: target, Name: "docs", Paths: []string{src}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	edit := func(mode string) string {
		t.Helper()
		_, loc, _ := admin.do("POST", fmt.Sprintf("/jobs/%d/edit", jobID), url.Values{"name": {"docs"}, "paths": {src}, "sched_kind": {"manual"}, "keep_last": {"5"}, "snapshots": {mode}})
		return loc
	}

	// The default: no setting, and the run carries none.
	_, _, page := admin.do("GET", fmt.Sprintf("/jobs/%d/edit", jobID), nil)
	if !strings.Contains(page, `<option value="" selected>`) || !strings.Contains(page, `name="snapshots"`) {
		t.Fatal("edit form lacks the snapshot setting with Automatic chosen")
	}
	if _, err := e.store.QueueBackup(ctx, jobID, "manual"); err != nil {
		t.Fatal(err)
	}
	finish := func(run *api.Run) {
		t.Helper()
		if err := e.store.FinishRun(ctx, agents[0].ID, run.ID, api.RunResult{Status: api.StatusSuccess}); err != nil {
			t.Fatal(err)
		}
	}
	run := poll("0.63.0")
	if run == nil || run.Snapshots != "" {
		t.Fatalf("default run: %+v", run)
	}
	finish(run)

	for _, mode := range []string{api.SnapshotsOff, api.SnapshotsRequired} {
		if loc := edit(mode); !strings.Contains(loc, "msg=") {
			t.Fatalf("edit %s: %s", mode, loc)
		}
		if j, _ := e.store.GetJob(ctx, jobID); j.Options.Snapshots != mode {
			t.Fatalf("%s not stored: %q", mode, j.Options.Snapshots)
		}
		if _, _, page := admin.do("GET", fmt.Sprintf("/jobs/%d/edit", jobID), nil); !strings.Contains(page, `<option value="`+mode+`" selected>`) {
			t.Errorf("edit form does not show %s", mode)
		}
		// An agent that would ignore the setting is refused with a reason.
		rid, _ := e.store.QueueBackup(ctx, jobID, "manual")
		if run := poll("0.63.0"); run != nil {
			t.Fatalf("%s: old agent got the run: %+v", mode, run)
		}
		if r, _ := e.store.GetRun(ctx, rid); r.Status != api.StatusFailed || !strings.Contains(r.Message, "snapshot setting") {
			t.Errorf("%s, old agent: %s %q", mode, r.Status, r.Message)
		}
		if _, err := e.store.QueueBackup(ctx, jobID, "manual"); err != nil {
			t.Fatal(err)
		}
		run := poll("0.64.0")
		if run == nil || run.Kind != api.KindBackup || run.Snapshots != mode {
			t.Fatalf("%s run: %+v", mode, run)
		}
		finish(run)
	}
	if loc := edit("sometimes"); !strings.Contains(loc, "err=") {
		t.Errorf("unknown snapshot setting accepted: %s", loc)
	}
}
