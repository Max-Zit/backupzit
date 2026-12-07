package server_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/api"
)

// 0.71 S26: the console stores at most 256 KiB of a run result's
// statistics, errors and command output; the run itself is kept with its
// status and snapshot. A disk inventory is written only when it changed,
// and one larger than 1 MiB is not kept.
func TestRunResultFieldCaps(t *testing.T) {
	x := newRemoveEnv(t, "0.71.0")
	ctx := x.e.ctx
	jobs, _ := x.e.store.ListJobs(ctx)
	runID, _ := x.e.store.QueueBackup(ctx, jobs[0].ID, "manual")
	if run, err := x.e.store.ClaimRun(ctx, x.agentID); err != nil || run == nil || run.ID != runID {
		t.Fatalf("claim: %+v %v", run, err)
	}
	var errs []string
	for i := 0; i < 5000; i++ {
		errs = append(errs, fmt.Sprintf("%04d %s", i, strings.Repeat("e", 100)))
	}
	big, _ := json.Marshal(map[string]string{"x": strings.Repeat("s", 300<<10)})
	res := api.RunResult{Status: api.StatusWarning, SnapshotID: "abc123", Stats: big, Errors: errs,
		Commands: []api.CommandResult{{Stage: "before", Output: strings.Repeat("o", 200<<10)}, {Stage: "after", Error: "exit 1", Output: strings.Repeat("p", 200<<10)}}}
	if err := x.e.store.FinishRun(ctx, x.agentID, runID, res); err != nil {
		t.Fatal(err)
	}
	run, err := x.e.store.GetRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != api.StatusWarning || run.SnapshotID != "abc123" {
		t.Fatalf("run %s %s", run.Status, run.SnapshotID)
	}
	if len(run.Stats) != 0 {
		t.Errorf("statistics of %d bytes kept", len(run.Stats))
	}
	n := 0
	for _, e := range run.Errors {
		n += len(e)
	}
	last := run.Errors[len(run.Errors)-2:]
	if n > 257<<10 || len(run.Errors) < 2000 || !strings.Contains(last[0], "more errors") || !strings.Contains(last[1], "statistics") || !strings.HasPrefix(run.Errors[0], "0000 ") {
		t.Errorf("errors: %d entries, %d bytes, last %q", len(run.Errors), n, last)
	}
	var cmds []api.CommandResult
	if err := json.Unmarshal(run.Commands, &cmds); err != nil || len(cmds) != 2 {
		t.Fatalf("commands: %v %d", err, len(cmds))
	}
	if out := len(cmds[0].Output) + len(cmds[1].Output); out > 257<<10 || len(cmds[0].Output) != 200<<10 || cmds[1].Error != "exit 1" || !strings.HasSuffix(cmds[1].Output, "…") {
		t.Errorf("command output %d + %d bytes, error %q", len(cmds[0].Output), len(cmds[1].Output), cmds[1].Error)
	}

	// Small results are stored as sent.
	runID, _ = x.e.store.QueueBackup(ctx, jobs[0].ID, "manual")
	if _, err := x.e.store.ClaimRun(ctx, x.agentID); err != nil {
		t.Fatal(err)
	}
	small := api.RunResult{Status: api.StatusSuccess, SnapshotID: "def", Stats: json.RawMessage(`{"files":3}`), Errors: []string{"one"},
		Commands: []api.CommandResult{{Stage: "before", Output: "ok"}}}
	if err := x.e.store.FinishRun(ctx, x.agentID, runID, small); err != nil {
		t.Fatal(err)
	}
	run, _ = x.e.store.GetRun(ctx, runID)
	if string(run.Stats) != `{"files": 3}` && string(run.Stats) != `{"files":3}` || len(run.Errors) != 1 || !strings.Contains(string(run.Commands), `"output": "ok"`) && !strings.Contains(string(run.Commands), `"output":"ok"`) {
		t.Errorf("small result changed: %s %v %s", run.Stats, run.Errors, run.Commands)
	}
}

func TestDiskInventoryWrittenWhenChanged(t *testing.T) {
	x := newRemoveEnv(t, "0.71.0")
	ctx := x.e.ctx
	inv := json.RawMessage(`[{"number":0,"size":1000,"model":"disk"}]`)
	poll := func(disks json.RawMessage) {
		if code := x.call("POST", api.PathPoll, api.PollRequest{Hostname: "PC-17", OS: "Windows 11", Version: "0.71.0", Disks: disks}, nil); code != 200 {
			t.Fatalf("poll: %d", code)
		}
	}
	at := func() string {
		var s *string
		if err := x.e.pool.QueryRow(ctx, `SELECT inventory_at::text FROM agents WHERE id=$1`, x.agentID).Scan(&s); err != nil {
			t.Fatal(err)
		}
		if s == nil {
			return ""
		}
		return *s
	}
	poll(inv)
	first := at()
	if first == "" {
		t.Fatal("inventory not stored")
	}
	poll(inv)
	if at() != first {
		t.Error("the same inventory was written again")
	}
	poll(json.RawMessage(`[{"number":0,"size":2000,"model":"disk"}]`))
	if at() == first {
		t.Error("a changed inventory was not written")
	}
	huge := json.RawMessage(`[{"model":"` + strings.Repeat("m", 2<<20) + `"}]`)
	poll(huge)
	a, _ := x.e.store.GetAgent(ctx, x.agentID)
	if len(a.Inventory) > 1<<20 {
		t.Errorf("inventory of %d bytes kept", len(a.Inventory))
	}
}
