package server_test

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vmware/govmomi"
	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// #152: the edit page of a VMware VM job offers the VMs' disks to leave
// out (independent ones cannot be chosen, they are never backed up); the
// ticked disks join the typed entries, a proxy agent older than 0.73 is
// refused instead of backing up every disk, and with four eyes a disk
// newly left out waits for the second user.
func TestVMwareExcludeDisks(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	model := simulator.ESX()
	defer model.Remove()
	if err := model.Create(); err != nil {
		t.Fatal(err)
	}
	model.Service.TLS = new(tls.Config)
	sim := model.Service.NewServer()
	defer sim.Close()
	simPass, _ := sim.URL.User.Password()

	// VM0 gets an independent disk next to its system disk.
	gc, err := govmomi.NewClient(ctx, sim.URL, true)
	if err != nil {
		t.Fatal(err)
	}
	vm0, err := find.NewFinder(gc.Client).VirtualMachine(ctx, "ha-host_VM0")
	if err != nil {
		t.Fatal(err)
	}
	devs, _ := vm0.Device(ctx)
	ctrl, err := devs.FindDiskController("scsi")
	if err != nil {
		t.Fatal(err)
	}
	indep := devs.CreateDisk(ctrl, types.ManagedObjectReference{}, "[LocalDS_0] ha-host_VM0/scratch.vmdk")
	indep.CapacityInKB = 1024
	indep.Backing.(*types.VirtualDiskFlatVer2BackingInfo).DiskMode = string(types.VirtualDiskModeIndependent_persistent)
	if err := vm0.AddDevice(ctx, indep); err != nil {
		t.Fatal(err)
	}
	_ = gc.Logout(ctx)

	targetID, _ := e.store.CreateTarget(ctx, server.Target{Name: "local", Kind: "local", URL: t.TempDir()})
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	cfg, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test")
	if err != nil {
		t.Fatal(err)
	}
	var proxy server.Agent
	agents, _ := e.store.ListAgents(ctx)
	for _, a := range agents {
		if a.UUID == cfg.AgentUUID {
			proxy = a
		}
	}
	admin := newClient(t, e)
	if !admin.login("admin", "admin-pass-123") {
		t.Fatal("login")
	}
	_, loc, body := admin.do("POST", "/vmware", url.Values{"reauth_password": {"admin-pass-123"}, "name": {"esxi1"}, "address": {sim.URL.Host}, "username": {sim.URL.User.Username()},
		"password": {simPass}, "proxy_agent_id": {fmt.Sprint(proxy.ID)}})
	if loc = confirmIdentity(t, admin, loc, body); !strings.Contains(loc, "msg=") {
		t.Fatalf("add host: %s", loc)
	}
	hosts, _ := e.store.ListVMwareHosts(ctx)
	if len(hosts) != 1 || hosts[0].Inv() == nil {
		t.Fatalf("hosts: %+v", hosts)
	}
	h := hosts[0]
	var g struct {
		VMID  int
		Disks []string
	}
	for _, x := range h.Inv().Guests {
		if x.Name == "ha-host_VM0" {
			g.VMID = x.VMID
			for _, d := range x.Disks {
				g.Disks = append(g.Disks, fmt.Sprintf("%s|%s|%v", d.Key, d.File, d.Independent))
			}
		}
	}
	sys := "[LocalDS_0] ha-host_VM0/disk1.vmdk"
	if !slices.Equal(g.Disks, []string{"scsi0:0|" + sys + "|false", "scsi0:1|[LocalDS_0] ha-host_VM0/scratch.vmdk|true"}) {
		t.Fatalf("inventory disks: %v", g.Disks)
	}

	_, loc, _ = admin.do("POST", "/jobs", url.Values{"name": {"esx vms"}, "agent_id": {fmt.Sprintf("vmware:%d", h.ID)}, "target_id": {fmt.Sprint(targetID)},
		"kind": {"vm"}, "vm_mode": {"selected"}, "vms": {fmt.Sprint(g.VMID)}, "exclude_disks": {"*_tmp.vmdk"}, "keep_last": {"3"}, "sched_kind": {"manual"}})
	m := regexp.MustCompile(`^/jobs/(\d+)`).FindStringSubmatch(loc)
	if m == nil {
		t.Fatalf("create job: %s", unflash(loc))
	}
	var jobID int64
	fmt.Sscan(m[1], &jobID)
	if j, _ := e.store.GetJob(ctx, jobID); strings.Join(j.Options.ExcludeDisks, "|") != "*_tmp.vmdk" {
		t.Fatalf("typed entry on create: %q", j.Options.ExcludeDisks)
	}
	editPage := func() string {
		_, _, p := admin.do("GET", fmt.Sprintf("/jobs/%d/edit", jobID), nil)
		return html.UnescapeString(p)
	}
	p := editPage()
	if !strings.Contains(p, `name="vmw_exclude_disk" value="`+sys+`"  >`) || !strings.Contains(p, "independent: never backed up") ||
		!strings.Contains(p, `name="vmw_disk_form"`) || !strings.Contains(p, ">*_tmp.vmdk</textarea>") {
		t.Fatalf("edit page lacks the disk choice:\n%s", p)
	}
	edit := func(c *client, picks ...string) string {
		_, loc, _ := c.do("POST", fmt.Sprintf("/jobs/%d/edit", jobID), url.Values{"name": {"esx vms"}, "vm_mode": {"selected"}, "vms": {fmt.Sprint(g.VMID)},
			"exclude_disks": {"*_tmp.vmdk"}, "vmw_disk_form": {"1"}, "vmw_exclude_disk": picks, "keep_last": {"3"}, "sched_kind": {"manual"}})
		return loc
	}
	disks := func() string {
		j, _ := e.store.GetJob(ctx, jobID)
		return strings.Join(j.Options.ExcludeDisks, "|")
	}
	if loc := edit(admin, sys, " "+strings.ToUpper(sys)+" "); !strings.Contains(loc, "msg=") || disks() != "*_tmp.vmdk|"+sys {
		t.Fatalf("tick the system disk: %s %q", unflash(loc), disks())
	}
	if p := editPage(); !strings.Contains(p, `value="`+sys+`" checked`) || !strings.Contains(p, ">*_tmp.vmdk</textarea>") {
		t.Error("edit page does not show the ticked disk, or repeats it in the text")
	}
	if _, _, p := admin.do("GET", fmt.Sprintf("/jobs/%d", jobID), nil); !strings.Contains(html.UnescapeString(p), sys) {
		t.Error("job page does not list the left-out disk")
	}

	// A proxy older than 0.73 would back up every disk: refused.
	runID, err := e.store.QueueBackup(ctx, jobID, "manual")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(api.PollRequest{Hostname: "proxy", OS: "Linux", Arch: "amd64", Version: "0.72.0"})
	req, _ := http.NewRequest("POST", e.ts.URL+api.PathPoll, bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+cfg.AgentUUID+":"+cfg.Secret)
	resp, err := e.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if r, _ := e.store.GetRun(ctx, runID); r.Status != api.StatusFailed || !strings.Contains(r.Message, "cannot exclude disks yet") || !strings.Contains(r.Message, "0.73.0") {
		t.Errorf("old proxy: %s %q", r.Status, r.Message)
	}

	// A current proxy gets the disks; the run page lists what was left out.
	runID, _ = e.store.QueueBackup(ctx, jobID, "manual")
	b, _ = json.Marshal(api.PollRequest{Hostname: "proxy", OS: "Linux", Arch: "amd64", Version: "0.73.0"})
	req, _ = http.NewRequest("POST", e.ts.URL+api.PathPoll, bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+cfg.AgentUUID+":"+cfg.Secret)
	resp, err = e.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var pr api.PollResponse
	json.NewDecoder(resp.Body).Decode(&pr)
	resp.Body.Close()
	if pr.Run == nil || pr.Run.ID != runID || strings.Join(pr.Run.VMExcludeDisks, "|") != "*_tmp.vmdk|"+sys {
		t.Fatalf("run for the proxy: %+v", pr.Run)
	}
	details, _ := json.Marshal(map[string]any{"guests": []map[string]any{{"vmid": g.VMID, "type": "vm", "name": "ha-host_VM0", "platform": "vmware",
		"consistency": "VM was off, disks read from a snapshot", "disks": 0, "excluded": []string{sys}, "independent": []string{"[LocalDS_0] ha-host_VM0/scratch.vmdk"}}}})
	e.store.FinishRun(ctx, proxy.ID, runID, api.RunResult{Status: api.StatusSuccess, SnapshotID: strings.Repeat("cd", 32), Details: details, Stats: json.RawMessage(`{}`)})
	if _, _, p := admin.do("GET", fmt.Sprintf("/runs/%d", runID), nil); !strings.Contains(html.UnescapeString(p), "excluded by the job: <span class=\"mono\">"+sys) ||
		!strings.Contains(html.UnescapeString(p), "not backed up (independent): <span class=\"mono\">[LocalDS_0] ha-host_VM0/scratch.vmdk") {
		t.Error("run page does not list the disks left out")
	}
	// The job page names the independent disks of the newest backup (0.73
	// review M3).
	if _, _, p := admin.do("GET", fmt.Sprintf("/jobs/%d", jobID), nil); !strings.Contains(html.UnescapeString(p), "not backed up (independent): <span class=\"mono\">ha-host_VM0: [LocalDS_0] ha-host_VM0/scratch.vmdk") {
		t.Error("job page does not list the independent disks of the newest backup")
	}

	// Taking the disk back is saved at once; with four eyes, leaving it out
	// again waits for a second user.
	if _, loc, _ := admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {"admin2"}, "role": {"admin"},
		"password": {"correct-horse-9"}, "password2": {"correct-horse-9"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("create admin2: %s", loc)
	}
	time.Sleep(10 * time.Millisecond)
	if _, loc, _ := admin.do("POST", "/settings/four-eyes", url.Values{"four_eyes": {"on"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("four-eyes on: %s", loc)
	}
	if loc := edit(admin); strings.Contains(loc, "Waiting") || disks() != "*_tmp.vmdk" {
		t.Fatalf("taking the disk back: %s %q", unflash(loc), disks())
	}
	if loc := edit(admin, sys); !strings.Contains(loc, "msg=Waiting") || disks() != "*_tmp.vmdk" {
		t.Fatalf("leaving the disk out not held: %s %q", unflash(loc), disks())
	}
	admin2 := newClient(t, e)
	admin2.login("admin2", "correct-horse-9")
	if _, _, p := admin2.do("GET", "/approvals", nil); !strings.Contains(html.UnescapeString(p), "VM disks left out from now on: "+sys) {
		t.Error("approvals page does not name the disk")
	}
}
