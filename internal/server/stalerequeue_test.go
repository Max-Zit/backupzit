package server_test

import (
	"testing"

	"github.com/max-zit/backupzit/internal/api"
)

// 0.71 S30: the console failed a run as stale (the agent did not poll for
// minutes) and the job was queued again; while the agent still lists the
// old run, the new backup of the same job is not handed out (two backups
// of one job at once). Once the old run ended, it is.
func TestStaleRunStillListedHoldsTheJob(t *testing.T) {
	x := newRemoveEnv(t, "0.52.0")
	ctx := x.e.ctx
	jobs, err := x.e.store.ListJobs(ctx)
	if err != nil || len(jobs) == 0 {
		t.Fatal("no job", err)
	}
	if _, err := x.e.pool.Exec(ctx, `UPDATE agents SET max_runs=3 WHERE id=$1`, x.agentID); err != nil {
		t.Fatal(err)
	}
	poll := func(req api.PollRequest) api.PollResponse {
		t.Helper()
		req.Hostname, req.OS, req.Arch, req.Version = "PC-17", "Windows 11", "amd64", "0.52.0"
		req.ReportsRuns, req.Parallel = true, true
		var resp api.PollResponse
		if code := x.call("POST", api.PathPoll, req, &resp); code != 200 {
			t.Fatalf("poll: %d", code)
		}
		return resp
	}
	old, err := x.e.store.QueueBackup(ctx, jobs[0].ID, "manual")
	if err != nil {
		t.Fatal(err)
	}
	if resp := poll(api.PollRequest{}); resp.Run == nil || resp.Run.ID != old {
		t.Fatalf("run %d not handed out: %+v", old, resp.Run)
	}
	// The agent fell silent; the console failed the run as stale and the
	// job is queued again (schedule or catch-up).
	if _, err := x.e.pool.Exec(ctx, `UPDATE runs SET status='failed', stale_failed=true, finished_at=now() WHERE id=$1`, old); err != nil {
		t.Fatal(err)
	}
	again, err := x.e.store.QueueBackup(ctx, jobs[0].ID, "catch-up")
	if err != nil {
		t.Fatal(err)
	}
	// The agent is back, still working on the old run, with room for more.
	if resp := poll(api.PollRequest{Busy: true, Running: 1, Runs: []int64{old}}); resp.Run != nil {
		t.Fatalf("second backup of the job handed out while the old one runs: run %d", resp.Run.ID)
	}
	if r, _ := x.e.store.GetRun(ctx, again); r.Status != api.StatusQueued {
		t.Fatalf("queued run is %s", r.Status)
	}
	// The old run ends (its late result is taken); now the job may run.
	if err := x.e.store.FinishRun(ctx, x.agentID, old, api.RunResult{Status: api.StatusSuccess, SnapshotID: "abcd"}); err != nil {
		t.Fatal(err)
	}
	if resp := poll(api.PollRequest{}); resp.Run == nil || resp.Run.ID != again {
		t.Fatalf("run %d not handed out after the old one ended: %+v", again, resp.Run)
	}
}
