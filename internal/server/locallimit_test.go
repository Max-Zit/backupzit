package server_test

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"bytes"
	"fmt"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/server"
)

// Four backups in a row may be started on the computer; the fifth is refused
// until one started any other way succeeds. The console is not limited, and
// each run carries what the console knows about the earlier backups.
func TestLocalBackupLimit(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	targetID, _ := e.store.CreateTarget(ctx, server.Target{Name: "local", Kind: "local", URL: t.TempDir()})
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	cfg, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test")
	if err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	call := func(p string, body any) (int, []byte) {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest("POST", e.ts.URL+p, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+cfg.AgentUUID+":"+cfg.Secret)
		resp, err := e.ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, out
	}
	n := 0
	// finish takes the queued run and ends it with a restore point.
	finish := func(status string) *api.Run {
		t.Helper()
		_, out := call(api.PathPoll, api.PollRequest{Hostname: "pc", Version: "0.83.0"})
		var pr api.PollResponse
		_ = json.Unmarshal(out, &pr)
		if pr.Run == nil {
			t.Fatalf("no run handed out: %s", out)
		}
		n++
		res := api.RunResult{Status: status, Message: "test"}
		if status != api.StatusFailed {
			res.SnapshotID = fmt.Sprintf("%064x", n)
		}
		if err := e.store.FinishRun(ctx, agents[0].ID, pr.Run.ID, res); err != nil {
			t.Fatal(err)
		}
		return pr.Run
	}
	for _, schedule := range []string{`{"kind":"daily","times":["22:00"]}`, `{"kind":"manual"}`} {
		jobID, err := e.store.CreateJob(ctx, server.Job{AgentID: agents[0].ID, TargetID: targetID, Name: "Documents " + schedule[9:12], Paths: []string{"/docs"},
			Schedule: schedule, Enabled: true, Retention: repo.RetentionPolicy{KeepLast: 7}})
		if err != nil {
			t.Fatal(err)
		}
		click := func() (int, string) {
			code, out := call(fmt.Sprintf("%s%d/run", api.PathJobRunPrefix, jobID), struct{}{})
			return code, string(out)
		}
		first := n
		for i := range 4 {
			if code, out := click(); code != 200 {
				t.Fatalf("click %d: %d %s", i+1, code, out)
			}
			if i == 1 { // a failed one does not count, and is not repeated as the console's own
				finish(api.StatusFailed)
				if code, out := click(); code != 200 {
					t.Fatalf("click after a failure: %d %s", code, out)
				}
			}
			run := finish(api.StatusSuccess)
			if !run.StartedLocally {
				t.Error("the run does not say it was started on the computer")
			}
		}
		for range 2 {
			if code, out := click(); code != 409 || !strings.Contains(out, "in a row") {
				t.Fatalf("fifth click: %d %s", code, out)
			}
		}
		log, _ := e.store.ListAudit(ctx, 100)
		entries := 0
		for _, a := range log {
			if a.Action == "job.local_limit" && strings.Contains(a.Detail, fmt.Sprintf("job %d ", jobID)) {
				entries++
			}
		}
		if entries != 1 {
			t.Errorf("%d audit entries for one series", entries)
		}
		admin := newClient(t, e)
		admin.login("admin", "admin-pass-123")
		if _, _, page := admin.do("GET", "/", nil); !strings.Contains(page, "backups in a row were started on") {
			t.Error("the dashboard does not tell")
		}
		// The console starts as many as it likes, and that ends the series.
		for range 6 {
			if _, err := e.store.QueueBackup(ctx, jobID, "manual"); err != nil {
				t.Fatal(err)
			}
			run := finish(api.StatusSuccess)
			if run.StartedLocally {
				t.Error("a backup of the console counts as started on the computer")
			}
			local := 0
			for _, o := range run.Origins {
				if o.Local {
					local++
				}
				if o.From == 0 || o.To < o.From {
					t.Errorf("origin without its time: %+v", o)
				}
			}
			if local != 4 || len(run.Origins) != n-first-2 {
				t.Errorf("%d origins, %d local, want %d and 4", len(run.Origins), local, n-first-2)
			}
		}
		if code, out := click(); code != 200 {
			t.Fatalf("after a backup of the console: %d %s", code, out)
		}
		finish(api.StatusSuccess)
		for range 3 {
			click()
			finish(api.StatusSuccess)
		}
		if code, _ := click(); code != 409 {
			t.Fatalf("the second series is not limited: %d", code)
		}
		// A day later: only a job without a schedule starts again.
		if err := e.store.ExecForTest(ctx, `UPDATE runs SET queued_at=queued_at - interval '25 hours' WHERE job_id=$1`, jobID); err != nil {
			t.Fatal(err)
		}
		want := 409
		if strings.Contains(schedule, "manual") {
			want = 200
		}
		if code, out := click(); code != want {
			t.Errorf("%s, a day later: %d %s, want %d", schedule, code, out, want)
		} else if code == 200 {
			finish(api.StatusSuccess)
		}
	}
}
