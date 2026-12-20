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
	"github.com/max-zit/backupzit/internal/imaging"
	"github.com/max-zit/backupzit/internal/server"
)

// #113: an image job for one disk names its disk by serial number or
// partition table ID. After a reboot that gives the system disk another
// number (and a Hyper-V cluster shared volume the old one), the run backs
// up the system disk; when the disk is gone, nothing is backed up. Jobs
// from before 0.66 take the disk their backups show, and wait for a choice
// when their backups show different disks. An image restore names its
// target disk the same way.
func TestImageJobDiskByKey(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	targetID, err := e.store.CreateTarget(ctx, server.Target{Name: "local", Kind: "local", URL: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	cfg, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test")
	if err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	a := agents[0]
	sys := func(n int) string {
		return fmt.Sprintf(`{"number":%d,"model":"Virtual Disk","serial":"SYS-1","size":137438953472,"sector_size":512,"style":"gpt","gpt_disk_id":"AAAA","system":true,"partitions":[{"number":1,"offset":1048576,"length":104857600,"gpt_id":"11111111-1111-1111-1111-111111111111","file_system":"FAT32"},{"number":3,"offset":209715200,"length":137000000000,"gpt_id":"33333333-3333-3333-3333-333333333333","mount_points":["C:\\"],"file_system":"NTFS"}]}`, n)
	}
	csv := func(n int) string {
		return fmt.Sprintf(`{"number":%d,"model":"MSFT Virtual HD","serial":"CSV-6T","size":6597069766656,"sector_size":512,"style":"gpt","gpt_disk_id":"BBBB","partitions":[{"number":2,"offset":1048576,"length":6597000000000,"gpt_id":"22222222-2222-2222-2222-222222222222","file_system":"CSVFS"}]}`, n)
	}
	inventory := func(version string, disks ...string) {
		t.Helper()
		req := api.PollRequest{Version: version}
		if len(disks) > 0 {
			req.Disks = json.RawMessage("[" + strings.Join(disks, ",") + "]")
		}
		if err := e.store.TouchAgent(ctx, a.ID, req, ""); err != nil {
			t.Fatal(err)
		}
	}
	poll := func(version string) *api.Run {
		t.Helper()
		b, _ := json.Marshal(api.PollRequest{Hostname: "node1", Version: version})
		req, _ := http.NewRequest("POST", e.ts.URL+api.PathPoll, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+cfg.AgentUUID+":"+cfg.Secret)
		resp, err := e.ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		out, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		var pr api.PollResponse
		json.Unmarshal(out, &pr)
		return pr.Run
	}
	inventory("0.66.0", sys(0), csv(38))

	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	_, loc, _ := admin.do("POST", "/jobs", url.Values{"kind": {"image"}, "name": {"C drive"}, "agent_id": {fmt.Sprint(a.ID)},
		"target_id": {fmt.Sprint(targetID)}, "image_disk": {"0"}, "image_parts": {"3"}, "sched_kind": {"manual"}, "keep_last": {"3"}})
	if strings.Contains(loc, "err=") {
		t.Fatalf("create: %s", unflash(loc))
	}
	jobs, _ := e.store.ListJobs(ctx)
	j := jobs[0]
	if k := j.Options.ImageDiskKey; k == nil || k.Serial != "SYS-1" || len(k.Partitions) != 1 || k.Partitions[0].GPTID != "33333333-3333-3333-3333-333333333333" {
		t.Fatalf("stored key: %+v", j.Options.ImageDiskKey)
	}

	// Reboot: the CSV has number 0, the system disk 5.
	inventory("", csv(0), sys(5))
	runID, _ := e.store.QueueBackup(ctx, j.ID, "manual")
	run := poll("0.66.0")
	if run == nil || run.ID != runID || run.ImageDisk != 5 || len(run.ImagePartitions) != 1 || run.ImagePartitions[0] != 3 || run.ImageDiskKey == nil || run.ImageDiskKey.Serial != "SYS-1" {
		t.Fatalf("run after renumbering: %+v", run)
	}
	if x, _ := e.store.GetJob(ctx, j.ID); *x.ImageDisk != 5 {
		t.Errorf("job keeps disk number %d", *x.ImageDisk)
	}
	e.store.FinishRun(ctx, a.ID, runID, api.RunResult{Status: api.StatusSuccess, SnapshotID: "aa"})
	_, _, page := admin.do("GET", fmt.Sprintf("/jobs/%d", j.ID), nil)
	for _, want := range []string{"Virtual Disk", "SYS-1", "disk 5 now"} {
		if !strings.Contains(page, want) {
			t.Errorf("job page lacks %q", want)
		}
	}

	// The system disk is gone and the agent is older than 0.66: no run,
	// instead of imaging the CSV.
	inventory("0.65.0", csv(0))
	old, _ := e.store.QueueBackup(ctx, j.ID, "manual")
	if run := poll("0.65.0"); run != nil {
		t.Fatalf("old agent got a run for a missing disk: %+v", run)
	}
	if r, _ := e.store.GetRun(ctx, old); r.Status != "failed" || !strings.Contains(r.Message, "is not connected now") || !strings.Contains(r.Message, "agents 0.66.0 and newer") {
		t.Fatalf("old agent run: %s %q", r.Status, r.Message)
	}
	// A 0.66 agent gets the key and checks itself (its disk list may be newer).
	inventory("0.66.0")
	runID, _ = e.store.QueueBackup(ctx, j.ID, "manual")
	if run := poll("0.66.0"); run == nil || run.ImageDiskKey == nil {
		t.Fatalf("0.66 agent: %+v", run)
	}
	e.store.FinishRun(ctx, a.ID, runID, api.RunResult{Status: api.StatusFailed, Message: "x"})

	// A job from before 0.66 (no key) whose backups show two disks.
	inventory("", sys(0), csv(38))
	legacyID, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobImage, Name: "legacy", AgentID: a.ID, TargetID: targetID, ImageDisk: ptr(0), Schedule: "", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	addRun := func(details string) {
		t.Helper()
		if _, err := e.pool.Exec(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, repo_url, target_id, status, details, finished_at)
			VALUES($1,$2,'image-backup','schedule','x',$3,'success',$4::jsonb, now())`, a.ID, legacyID, targetID, details); err != nil {
			t.Fatal(err)
		}
	}
	addRun(`{"number":0,"model":"Virtual Disk","size":137438953472,"style":"gpt","gpt_disk_id":"AAAA","partitions":[]}`)
	addRun(`{"number":0,"model":"MSFT Virtual HD","size":6597069766656,"style":"gpt","gpt_disk_id":"BBBB","partitions":[]}`)
	lr, _ := e.store.QueueBackup(ctx, legacyID, "manual")
	if run := poll("0.66.0"); run != nil {
		t.Fatalf("legacy job with two disks got a run: %+v", run)
	}
	if r, _ := e.store.GetRun(ctx, lr); r.Status != "failed" || !strings.Contains(r.Message, "show different disks") {
		t.Fatalf("legacy run: %s %q", r.Status, r.Message)
	}
	_, _, page = admin.do("GET", fmt.Sprintf("/jobs/%d", legacyID), nil)
	if !strings.Contains(page, "show different disks") || !strings.Contains(page, "Choose the disk") {
		t.Error("job page does not ask to choose the disk")
	}
	// The edit page offers the disks; choosing one names it by key.
	_, _, page = admin.do("GET", fmt.Sprintf("/jobs/%d/edit", legacyID), nil)
	for _, want := range []string{`name="image_disk_choice" value="keep"`, `name="image_disk_choice" value="0"`, `name="image_parts_0"`, "CSV-6T"} {
		if !strings.Contains(page, want) {
			t.Errorf("edit page lacks %q", want)
		}
	}
	_, loc, _ = admin.do("POST", fmt.Sprintf("/jobs/%d/edit", legacyID), url.Values{"name": {"legacy"}, "sched_kind": {"manual"}, "keep_last": {"3"},
		"image_disk_choice": {"0"}, "image_parts_0": {"1", "3"}, "reauth_password": {"admin-pass-123"}}) // shorter retention than stored (0.78 S3)
	if strings.Contains(loc, "err=") {
		t.Fatalf("choose disk: %s", unflash(loc))
	}
	lj, _ := e.store.GetJob(ctx, legacyID)
	if k := lj.Options.ImageDiskKey; k == nil || k.Serial != "SYS-1" || len(k.Partitions) != 0 || lj.ImagePartitions != nil {
		t.Fatalf("chosen disk: %+v %v", lj.Options.ImageDiskKey, lj.ImagePartitions)
	}
	// Saving the edit page as it is keeps the disk.
	admin.do("POST", fmt.Sprintf("/jobs/%d/edit", legacyID), url.Values{"name": {"legacy 2"}, "sched_kind": {"manual"}, "keep_last": {"3"}, "image_disk_choice": {"keep"}})
	if lj2, _ := e.store.GetJob(ctx, legacyID); lj2.Options.ImageDiskKey == nil || lj2.Options.ImageDiskKey.Serial != "SYS-1" || lj2.Name != "legacy 2" {
		t.Fatalf("kept disk: %+v", lj2.Options.ImageDiskKey)
	}

	// A job from before 0.66 whose backups show one disk takes that one,
	// not the disk with its number now.
	oneID, _ := e.store.CreateJob(ctx, server.Job{Kind: server.JobImage, Name: "one", AgentID: a.ID, TargetID: targetID, ImageDisk: ptr(38), Schedule: "", Enabled: true})
	legacyID = oneID
	addRun(`{"number":0,"model":"Virtual Disk","size":137438953472,"style":"gpt","gpt_disk_id":"AAAA","partitions":[]}`)
	or, _ := e.store.QueueBackup(ctx, oneID, "manual")
	if run := poll("0.66.0"); run == nil || run.ID != or || run.ImageDisk != 0 || run.ImageDiskKey == nil || run.ImageDiskKey.GPTDiskID != "AAAA" {
		t.Fatalf("legacy job with one disk: %+v", run)
	}
	e.store.FinishRun(ctx, a.ID, or, api.RunResult{Status: api.StatusFailed, Message: "x"})

	// Image restore: the target disk's identity goes with the run.
	bk, _ := e.store.QueueBackup(ctx, j.ID, "manual")
	poll("0.66.0")
	e.store.FinishRun(ctx, a.ID, bk, api.RunResult{Status: api.StatusSuccess, SnapshotID: "bb", Details: json.RawMessage(`{"number":0,"model":"Virtual Disk","size":137438953472,"style":"gpt","partitions":[]}`)})
	if _, err := e.store.QueueImageRestore(ctx, bk, a.ID, server.ImageRestoreOptions{TargetDisk: 7}); err == nil || !strings.Contains(err.Error(), "not in the disk list") {
		t.Fatalf("restore to an unknown disk: %v", err)
	}
	rr, err := e.store.QueueImageRestore(ctx, bk, a.ID, server.ImageRestoreOptions{TargetDisk: 38})
	if err != nil {
		t.Fatal(err)
	}
	if run := poll("0.66.0"); run == nil || run.ID != rr || run.TargetDisk != 38 || run.TargetIdentity == nil || run.TargetIdentity.Serial != "CSV-6T" || run.TargetIdentity.GPTDiskID != "BBBB" {
		t.Fatalf("restore run: %+v", run)
	}
	_ = imaging.AllDisks
}

func ptr[T any](v T) *T { return &v }
