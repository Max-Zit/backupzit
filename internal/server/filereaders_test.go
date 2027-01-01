package server_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// 0.67 (#88): a files job can set how many files it reads at once (0:
// automatic); the agent gets the number with the run, an edit form without
// the field keeps it, and values outside 0 to 16 are refused.
func TestFileReadersOption(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	targetID, _ := e.store.CreateTarget(ctx, server.Target{Name: "local", Kind: "local", URL: t.TempDir()})
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	cfg, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test")
	if err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	if _, _, page := admin.do("GET", "/jobs/new", nil); !strings.Contains(page, `name="file_readers"`) {
		t.Error("the job form has no Files read at once field")
	}
	create := func(n string) string {
		_, loc, _ := admin.do("POST", "/jobs", url.Values{"kind": {"files"}, "name": {"docs " + n}, "agent_id": {fmt.Sprint(agents[0].ID)},
			"target_id": {fmt.Sprint(targetID)}, "paths": {"/srv/docs"}, "file_readers": {n}, "sched_kind": {"manual"}, "keep_last": {"3"}})
		return unflash(loc)
	}
	if loc := create("17"); !strings.Contains(loc, "0 (automatic) to 16") {
		t.Fatalf("17 accepted: %s", loc)
	}
	if loc := create("3"); strings.Contains(loc, "err=") {
		t.Fatalf("create: %s", loc)
	}
	jobs, _ := e.store.ListJobs(ctx)
	j := jobs[0]
	if j.Options.FileReaders != 3 {
		t.Fatalf("stored %d", j.Options.FileReaders)
	}
	admin.do("POST", fmt.Sprintf("/jobs/%d/edit", j.ID), url.Values{"name": {j.Name}, "paths": {"/srv/docs"}, "sched_kind": {"manual"}, "keep_last": {"3"}})
	if x, _ := e.store.GetJob(ctx, j.ID); x.Options.FileReaders != 3 {
		t.Fatalf("an edit without the field changed it to %d", x.Options.FileReaders)
	}
	runID, _ := e.store.QueueBackup(ctx, j.ID, "manual")
	b, _ := json.Marshal(api.PollRequest{Hostname: "pc", Version: "0.67.0"})
	req, _ := http.NewRequest("POST", e.ts.URL+api.PathPoll, bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+cfg.AgentUUID+":"+cfg.Secret)
	resp, err := e.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var pr api.PollResponse
	_ = json.Unmarshal(out, &pr)
	if pr.Run == nil || pr.Run.ID != runID || pr.Run.FileReaders != 3 {
		t.Fatalf("run: %+v", pr.Run)
	}
}
