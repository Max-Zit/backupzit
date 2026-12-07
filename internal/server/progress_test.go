package server_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/api"
)

// The agent reports the progress of a running backup with its polls and
// Activity, the job page and the run page show it.
func TestRunProgress(t *testing.T) {
	x := newRemoveEnv(t, "0.42.8")
	ctx := x.e.ctx
	jobs, err := x.e.store.ListJobs(ctx)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("jobs: %v %v", jobs, err)
	}
	runID, _ := x.e.store.QueueBackup(ctx, jobs[0].ID, "manual")
	if run, err := x.e.store.ClaimRun(ctx, x.agentID); err != nil || run == nil || run.ID != runID {
		t.Fatalf("claim: %+v %v", run, err)
	}
	poll := func(p api.RunProgress) {
		p.RunID = runID
		x.call("POST", api.PathPoll, api.PollRequest{Hostname: "PC-17", OS: "Windows 11", Arch: "amd64", Version: "0.42.8", Running: 1, Progress: []api.RunProgress{p}}, nil)
	}
	page := func(p string) string {
		code, _, body := x.admin.do("GET", p, nil)
		if code != 200 {
			t.Fatalf("%s: %d", p, code)
		}
		return body
	}
	if strings.Contains(page("/runs"), "<progress") {
		t.Fatal("progress shown before the agent reported any")
	}

	// Size known (disk image, VM): exact percentage.
	poll(api.RunProgress{Done: 400 << 20, Total: 1000 << 20})
	for _, p := range []string{"/runs", fmt.Sprint("/runs/", runID), fmt.Sprint("/jobs/", jobs[0].ID), "/"} {
		if b := page(p); !strings.Contains(b, `<progress max="100" value="40">`) || !strings.Contains(b, "<b>40%</b>") {
			t.Fatalf("%s: no 40%% progress", p)
		}
	}

	// File backup: estimated from the 10 files of the previous backup.
	poll(api.RunProgress{Done: 1 << 20, Files: 4})
	if b := page("/runs"); !strings.Contains(b, `value="40"`) || !strings.Contains(b, "<b>≈40%</b>") || !strings.Contains(b, "4 files") {
		t.Fatal("no estimated progress")
	}
	// More files than last time: no percentage, only the counts.
	poll(api.RunProgress{Done: 2 << 20, Files: 25})
	if b := page("/runs"); strings.Contains(b, "<progress") || !strings.Contains(b, "25 files") {
		t.Fatal("estimate shown past the previous file count")
	}

	// R-2 (0.55): a step after the data shows with its count, not a silent 100 %.
	poll(api.RunProgress{Done: 1000 << 20, Total: 1000 << 20, Stage: "locks", StageDone: 3200, StageTotal: 11000})
	if b := page(fmt.Sprint("/runs/", runID)); !strings.Contains(b, "Extending object locks 3200 / 11000") {
		t.Fatal("the lock extension step is not shown")
	}
	poll(api.RunProgress{Done: 0, Total: 0, Stage: "locks-read", StageDone: 77})
	if b := page(fmt.Sprint("/runs/", runID)); !strings.Contains(b, "Reading the kept backups for the object locks: 77 read") {
		t.Fatal("reading the kept backups is not shown")
	}

	// #44 (0.57): a VM backup shows the VM it is on and the VMs finished.
	poll(api.RunProgress{Done: 300 << 20, Total: 1000 << 20, VM: "web-01", VMsDone: 1, VMsTotal: 4,
		VMsFinished: []api.VMFinished{{Name: "db-<01>", Failed: true}}})
	for _, p := range []string{"/runs", fmt.Sprint("/runs/", runID)} {
		if b := page(p); !strings.Contains(b, "VM 2 of 4: web-01") {
			t.Fatalf("%s: current VM not shown", p)
		}
	}
	if b := page(fmt.Sprint("/runs/", runID)); !strings.Contains(b, "db-&lt;01&gt;") || !strings.Contains(b, `badge failed`) {
		t.Fatal("finished VM not listed (escaped) with its result")
	}

	// Finished runs show no progress.
	if err := x.e.store.FinishRun(ctx, x.agentID, runID, api.RunResult{Status: api.StatusSuccess}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(page("/runs"), "<progress") {
		t.Fatal("progress shown for a finished run")
	}
}

// 0.71 X5: the console keeps progress only of the agent's own running
// runs, at most 64 per poll: a long list of made-up run IDs, a run that is
// only queued or one that has finished is not kept.
func TestRunProgressOwnRunsOnly(t *testing.T) {
	x := newRemoveEnv(t, "0.71.0")
	ctx := x.e.ctx
	jobs, _ := x.e.store.ListJobs(ctx)
	runID, _ := x.e.store.QueueBackup(ctx, jobs[0].ID, "manual")
	if run, err := x.e.store.ClaimRun(ctx, x.agentID); err != nil || run == nil || run.ID != runID {
		t.Fatalf("claim: %+v %v", run, err)
	}
	queued, _ := x.e.store.QueueBackup(ctx, jobs[0].ID, "manual")
	poll := func(list []api.RunProgress) {
		if code := x.call("POST", api.PathPoll, api.PollRequest{Hostname: "PC-17", OS: "Windows 11", Arch: "amd64", Version: "0.71.0", Running: 1, Progress: list}, nil); code != 200 {
			t.Fatalf("poll: %d", code)
		}
	}
	var junk []api.RunProgress
	for i := int64(1); i <= 5000; i++ {
		junk = append(junk, api.RunProgress{RunID: runID + 1000 + i, Done: 1})
	}
	poll(append(junk, api.RunProgress{RunID: queued, Done: 1}))
	if n := x.e.srv.LiveProgressRuns(); n != 0 {
		t.Fatalf("progress of %d runs kept from made-up and queued run IDs", n)
	}
	// Past the first 64 entries even the own run is not read.
	poll(append(junk[:64:64], api.RunProgress{RunID: runID, Done: 5}))
	if n := x.e.srv.LiveProgressRuns(); n != 0 {
		t.Fatalf("progress of %d runs kept past the limit", n)
	}
	poll(append([]api.RunProgress{{RunID: runID, Done: 5}, {RunID: runID, Done: 6}}, junk[:100]...))
	if n := x.e.srv.LiveProgressRuns(); n != 1 {
		t.Fatalf("progress of %d runs kept, want the own running one", n)
	}
}
