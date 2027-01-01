package server_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/imaging"
	"github.com/max-zit/backupzit/internal/server"
)

// #83: an All disks job leaves out chosen disks, named by serial number,
// model and size (or disk ID), not by number. The form, the job page, the
// edit page and the run carry them; agents before 0.64 are refused instead
// of imaging every disk; leaving a disk out waits for a second user with
// four-eyes approval.
func TestImageAllDisksExcept(t *testing.T) {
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
	const sys = `{"number":0,"model":"System SSD","serial":"SYS-1","size":536870912000,"sector_size":512,"style":"gpt","gpt_disk_id":"AAAA","system":true,"partitions":[{"number":3,"offset":1048576,"length":536000000000,"mount_points":["C:\\"],"file_system":"NTFS"}]}`
	const games = `{"number":1,"model":"Games NVMe","serial":"GAME-7","size":2199023255552,"sector_size":512,"style":"gpt","gpt_disk_id":"BBBB","partitions":[{"number":2,"offset":1048576,"length":2199000000000,"mount_points":["E:\\"],"file_system":"NTFS"}]}`
	const data = `{"number":2,"model":"Virtual Disk","size":107374182400,"sector_size":512,"style":"gpt","gpt_disk_id":"3f2504e0-4f89-11d3-9a0c-0305e82c3301","partitions":[{"number":2,"offset":1048576,"length":107000000000,"mount_points":["D:\\"],"file_system":"NTFS"}]}`
	const usb = `{"number":3,"model":"USB Backup","serial":"USB-9","size":4398046511104,"sector_size":512,"style":"gpt","bus":"usb","partitions":[{"number":1,"offset":1048576,"length":4398000000000,"mount_points":["F:\\"],"file_system":"NTFS"}]}`
	// inventory reports disks (none: unchanged) and the agent's version.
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
	inventory("0.63.0", sys, games, data, usb)

	gamesKey := imaging.DiskKey{Model: "Games NVMe", Serial: "GAME-7", Size: 2199023255552}
	dataKey := imaging.DiskKey{Model: "Virtual Disk", Size: 107374182400, GPTDiskID: "3F2504E0-4F89-11D3-9A0C-0305E82C3301"}
	sysKey := imaging.DiskKey{Model: "System SSD", Serial: "SYS-1", Size: 536870912000}
	value := func(k imaging.DiskKey) string { b, _ := json.Marshal(k); return string(b) }
	// The form sends the disks as the job page's script names them.
	gamesForm := `{"model":" Games NVMe ","serial":"GAME-7 ","size":2199023255552}`

	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	if _, _, page := admin.do("GET", "/jobs/new", nil); !strings.Contains(page, `name="image_exclude_form"`) || !strings.Contains(page, "data-exclude=") {
		t.Error("the job form lacks the choice of disks to leave out")
	}
	create := func(disk string, ex ...string) string {
		_, loc, _ := admin.do("POST", "/jobs", url.Values{"kind": {"image"}, "name": {"PC " + disk}, "agent_id": {fmt.Sprint(a.ID)},
			"target_id": {fmt.Sprint(targetID)}, "image_disk": {disk}, "image_exclude_form": {"1"}, "image_exclude": ex,
			"sched_kind": {"manual"}, "keep_last": {"3"}})
		return loc
	}
	if loc := create("-1", gamesForm); !strings.Contains(unflash(loc), "(0.63.0) cannot leave disks out of All disks yet; update it to 0.64.0 or newer") {
		t.Fatalf("agent 0.63: %s", unflash(loc))
	}
	inventory("0.64.0")
	for want, ex := range map[string][]string{
		"leave at least one internal disk in the job":    {gamesForm, value(dataKey), value(sysKey)},
		"needs a serial number or a disk ID":             {`{"model":"Some disk","size":5}`},
		"invalid disk to leave out":                      {`{"model":"x\u0007","serial":"1","size":5}`},
		"a disk to leave out needs a serial number or a": {"not json"},
	} {
		if loc := create("-1", ex...); !strings.Contains(unflash(loc), want) {
			t.Errorf("%q: %s", want, unflash(loc))
		}
	}
	if jobs, _ := e.store.ListJobs(ctx); len(jobs) != 0 {
		t.Fatalf("refused jobs were created: %d", len(jobs))
	}
	if loc := create("-1", gamesForm, gamesForm); strings.Contains(loc, "err=") {
		t.Fatalf("create: %s", unflash(loc))
	}
	// A single-disk job leaves nothing out.
	if loc := create("0", gamesForm); strings.Contains(loc, "err=") {
		t.Fatalf("create single disk: %s", unflash(loc))
	}
	var j, single server.Job
	jobs, _ := e.store.ListJobs(ctx)
	for _, x := range jobs {
		if *x.ImageDisk == imaging.AllDisks {
			j = x
		} else {
			single = x
		}
	}
	if !slices.Equal(j.Options.ImageExclude, []imaging.DiskKey{gamesKey}) || len(single.Options.ImageExclude) != 0 {
		t.Fatalf("stored: all disks %+v, single disk %+v", j.Options.ImageExclude, single.Options.ImageExclude)
	}
	_, _, page := admin.do("GET", fmt.Sprintf("/jobs/%d", j.ID), nil)
	for _, want := range []string{"Disks left out", "Disk 1", "Games NVMe", "GAME-7", "2.0 TiB"} {
		if !strings.Contains(page, want) {
			t.Errorf("job page lacks %q", want)
		}
	}

	poll := func(version string) *api.Run {
		b, _ := json.Marshal(api.PollRequest{Hostname: "pc", Version: version})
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
	// An agent that went back to 0.63 would image every disk: no run.
	old, _ := e.store.QueueBackup(ctx, j.ID, "manual")
	if run := poll("0.63.0"); run != nil {
		t.Fatalf("agent 0.63 got the run: %+v", run)
	}
	if r, _ := e.store.GetRun(ctx, old); r.Status != "failed" || !strings.Contains(r.Message, "cannot leave disks out of All disks yet; update it to 0.64.0") {
		t.Fatalf("agent 0.63 run: %s %q", r.Status, r.Message)
	}
	runID, _ := e.store.QueueBackup(ctx, j.ID, "manual")
	if run := poll("0.64.0"); run == nil || run.ID != runID || run.ImageDisk != -1 || !slices.Equal(run.ImageExclude, []api.DiskKey{api.DiskKey(gamesKey)}) {
		t.Fatalf("run for agent 0.64: %+v", run)
	}

	// The edit page offers the internal disks, the left-out one ticked.
	_, _, page = admin.do("GET", fmt.Sprintf("/jobs/%d/edit", j.ID), nil)
	for _, want := range []string{`name="image_exclude_form"`, "Leave out of All disks", "System SSD", "Virtual Disk", "GPT disk ID", "(system disk)"} {
		if !strings.Contains(page, want) {
			t.Errorf("edit page lacks %q", want)
		}
	}
	if strings.Contains(page, "USB Backup") {
		t.Error("edit page offers the USB disk")
	}
	if i := strings.Index(page, `<span class="mono">GAME-7</span>`); i < 0 || !strings.Contains(page[strings.LastIndex(page[:i], "<label"):i], "checked") {
		t.Error("the left-out disk is not ticked")
	}
	edit := func(c *client, v url.Values) string {
		v.Set("name", j.Name)
		v.Set("sched_kind", "manual")
		v.Set("keep_last", "3")
		_, loc, _ := c.do("POST", fmt.Sprintf("/jobs/%d/edit", j.ID), v)
		return loc
	}
	exclude := func() []imaging.DiskKey {
		x, _ := e.store.GetJob(ctx, j.ID)
		return x.Options.ImageExclude
	}
	if loc := edit(admin, url.Values{"image_exclude_form": {"1"}, "image_exclude": {value(dataKey)}}); strings.Contains(loc, "err=") {
		t.Fatalf("edit: %s", unflash(loc))
	}
	if got := exclude(); !slices.Equal(got, []imaging.DiskKey{dataKey}) {
		t.Fatalf("after edit: %+v", got)
	}
	// A form without the choice keeps them; one with none ticked clears them.
	edit(admin, url.Values{})
	if got := exclude(); len(got) != 1 {
		t.Fatalf("kept: %+v", got)
	}
	edit(admin, url.Values{"image_exclude_form": {"1"}})
	if got := exclude(); len(got) != 0 {
		t.Fatalf("cleared: %+v", got)
	}
	// A disk that is not connected now may stay left out (the run notes it).
	inventory("", sys, data, usb)
	if loc := edit(admin, url.Values{"image_exclude_form": {"1"}, "image_exclude": {value(gamesKey)}}); strings.Contains(loc, "err=") {
		t.Fatalf("disconnected disk: %s", unflash(loc))
	}
	_, _, page = admin.do("GET", fmt.Sprintf("/jobs/%d", j.ID), nil)
	if !strings.Contains(page, "not connected now") {
		t.Error("job page does not say the left-out disk is not connected")
	}
	// Two disks with one serial number, model and size cannot be told apart.
	inventory("", sys, games, strings.Replace(games, `"number":1`, `"number":4`, 1), data)
	if loc := edit(admin, url.Values{"image_exclude_form": {"1"}, "image_exclude": {value(gamesKey)}}); !strings.Contains(unflash(loc), "disks 1 and 4 of pc cannot be told apart") {
		t.Fatalf("duplicate disks: %s", unflash(loc))
	}
	inventory("", sys, games, data, usb)
	edit(admin, url.Values{"image_exclude_form": {"1"}})

	// Four eyes: leaving a disk out waits for a second user.
	if _, loc, _ := admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {"admin2"}, "role": {"admin"},
		"password": {"correct-horse-9"}, "password2": {"correct-horse-9"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("create admin2: %s", loc)
	}
	time.Sleep(10 * time.Millisecond)
	if _, loc, _ := admin.do("POST", "/settings/four-eyes", url.Values{"four_eyes": {"on"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("four-eyes on: %s", loc)
	}
	if loc := edit(admin, url.Values{"image_exclude_form": {"1"}, "image_exclude": {value(gamesKey)}}); !strings.Contains(loc, "msg=Waiting") {
		t.Fatalf("leaving a disk out not held: %s", unflash(loc))
	}
	if got := exclude(); len(got) != 0 {
		t.Fatalf("left out before the approval: %+v", got)
	}
	admin2 := newClient(t, e)
	admin2.login("admin2", "correct-horse-9")
	_, _, page = admin2.do("GET", "/approvals", nil)
	if !strings.Contains(page, "Left out of All disks from now on: Games NVMe, 2.0 TiB, serial GAME-7") {
		t.Error("approvals page does not name the disk")
	}
	var id int64
	e.pool.QueryRow(ctx, `SELECT id FROM approvals WHERE status='pending' AND action='job.update'`).Scan(&id)
	if _, loc, _ := admin2.do("POST", fmt.Sprintf("/approvals/%d/approve", id), url.Values{}); !strings.Contains(loc, "msg=") {
		t.Fatalf("approve: %s", loc)
	}
	if got := exclude(); !slices.Equal(got, []imaging.DiskKey{gamesKey}) {
		t.Fatalf("after the approval: %+v", got)
	}
	// Taking a disk back into the job is saved at once.
	if loc := edit(admin, url.Values{"image_exclude_form": {"1"}}); strings.Contains(loc, "Waiting") || len(exclude()) != 0 {
		t.Fatalf("taking the disk back: %s %+v", unflash(loc), exclude())
	}
}
