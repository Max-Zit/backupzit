package server_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/api"
)

// The REST API returns the progress of a running run with the same figures
// as the run page: stage, unit, percent, count, and for a file backup the
// time left estimated from the time so far (0.72). Finished runs have none.
func TestRunProgressInTheAPI(t *testing.T) {
	x := newRemoveEnv(t, "0.71.0")
	ctx := x.e.ctx
	jobs, _ := x.e.store.ListJobs(ctx)
	runID, _ := x.e.store.QueueBackup(ctx, jobs[0].ID, "manual")
	if run, err := x.e.store.ClaimRun(ctx, x.agentID); err != nil || run == nil || run.ID != runID {
		t.Fatalf("claim: %+v %v", run, err)
	}
	// Started ten minutes ago; 4 of the previous backup's 10 files done.
	if _, err := x.e.pool.Exec(ctx, `UPDATE runs SET started_at=now()-interval '10 minutes' WHERE id=$1`, runID); err != nil {
		t.Fatal(err)
	}
	if code := x.call("POST", api.PathPoll, api.PollRequest{Hostname: "PC-17", OS: "Windows 11", Arch: "amd64", Version: "0.71.0", Running: 1,
		Progress: []api.RunProgress{{RunID: runID, Done: 1 << 20, Files: 4}}}, nil); code != 200 {
		t.Fatalf("poll: %d", code)
	}
	tok := apiToken(t, x.admin, "viewer")
	type prog struct {
		Stage       string `json:"stage"`
		Unit        string `json:"unit"`
		Done        uint64 `json:"done"`
		Percent     *int   `json:"percent"`
		Estimated   bool   `json:"estimated"`
		Count       uint64 `json:"count"`
		CountUnit   string `json:"count_unit"`
		SecondsLeft *int64 `json:"seconds_left"`
	}
	get := func() *prog {
		t.Helper()
		code, body := apiCall(t, x.e, tok, "GET", fmt.Sprint("/api/v1/runs/", runID))
		var r struct {
			Progress *prog `json:"progress"`
		}
		if code != 200 || json.Unmarshal([]byte(body), &r) != nil {
			t.Fatalf("run: %d %s", code, body)
		}
		return r.Progress
	}
	p := get()
	if p == nil || p.Stage != "reading" || p.Unit != "bytes" || p.Done != 1<<20 || p.Percent == nil || *p.Percent != 40 || !p.Estimated ||
		p.Count != 4 || p.CountUnit != "files" || p.SecondsLeft == nil || *p.SecondsLeft < 890 || *p.SecondsLeft > 960 {
		t.Fatalf("progress: %+v", p)
	}
	if code, body := apiCall(t, x.e, tok, "GET", "/api/v1/runs?status=running"); code != 200 || !strings.Contains(body, `"stage":"reading"`) {
		t.Errorf("run list: %d %s", code, body)
	}
	// The run page shows the time left too.
	if _, _, b := x.admin.do("GET", fmt.Sprint("/runs/", runID), nil); !strings.Contains(b, "about 15 min left") {
		t.Error("the run page shows no time left")
	}
	// A Microsoft 365 job counts items.
	if _, err := x.e.pool.Exec(ctx, `UPDATE jobs SET kind='m365' WHERE id=$1`, jobs[0].ID); err != nil {
		t.Fatal(err)
	}
	if p := get(); p == nil || p.CountUnit != "items" {
		t.Errorf("Microsoft 365: %+v", p)
	}
	if err := x.e.store.FinishRun(ctx, x.agentID, runID, api.RunResult{Status: api.StatusSuccess}); err != nil {
		t.Fatal(err)
	}
	if p := get(); p != nil {
		t.Errorf("progress of a finished run: %+v", p)
	}
}
