package server_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	xhtml "golang.org/x/net/html"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
	"github.com/max-zit/backupzit/internal/uicheck"
)

// Restore to another hypervisor (0.74): the form on a VM restore point, the
// checks before a run is queued and the run the target's agent gets.
func TestVMCrossRestore(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	targetID, _ := e.store.CreateTarget(ctx, server.Target{Name: "local", Kind: "local", URL: t.TempDir()})
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	type enrolled struct {
		a   server.Agent
		cfg *agent.Config
	}
	enroll := func(host, version, inv string) enrolled {
		cfg, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test")
		if err != nil {
			t.Fatal(err)
		}
		agents, _ := e.store.ListAgents(ctx)
		for _, a := range agents {
			if a.UUID == cfg.AgentUUID {
				req := api.PollRequest{Hostname: host, OS: "Linux", Version: version}
				if inv != "" {
					req.Hypervisor = json.RawMessage(inv)
				}
				if err := e.store.TouchAgent(ctx, a.ID, req, ""); err != nil {
					t.Fatal(err)
				}
				a, _ = e.store.GetAgent(ctx, a.ID)
				return enrolled{a, cfg}
			}
		}
		t.Fatal("agent missing")
		return enrolled{}
	}
	hv := enroll("HV1", "0.74.0", `{"platform":"hyperv","node":"HV1","cluster_name":"HVC","guests":[],"storage":["C:\\ClusterStorage\\Volume1","D:\\VMs"]}`)
	pve := enroll("pve1", "0.74.0", `{"node":"pve1","guests":[],"storage":["local-lvm","local"],"storage_info":[{"id":"local-lvm","type":"lvmthin","vms":true},{"id":"local","type":"dir","containers":true}]}`)
	old := enroll("pve2", "0.73.1", `{"node":"pve2","guests":[],"storage":["tank"]}`)
	// 0.75 review S7: an agent running a recovery system is not offered
	// and refused on a crafted POST.
	rec := enroll("pve3", "0.74.0", `{"node":"pve3","guests":[],"storage":["local-lvm"]}`)
	if _, err := e.pool.Exec(ctx, `UPDATE agents SET recovery=true WHERE id=$1`, rec.a.ID); err != nil {
		t.Fatal(err)
	}
	proxy := enroll("proxy", "0.74.0", "")
	vcInv, _ := json.Marshal(map[string]any{"platform": "vmware", "node": "vc1", "version": "vCenter Server 8.0", "guests": []any{},
		"storage": []string{"datastore1", "backupzit-instant-1"}, "hosts": []string{"esx1", "esx2"}})
	hostID, err := e.store.CreateVMwareHost(ctx, server.VMwareHost{Name: "vc1", Address: "vc1.lab", Username: "u", Password: "p",
		ProxyAgentID: &proxy.a.ID, RepoDir: "esxi-vc1", Inventory: vcInv, Version: "vCenter Server 8.0"})
	if err != nil {
		t.Fatal(err)
	}

	backup := func(agentID int64, guests string) int64 {
		var id int64
		if err := e.pool.QueryRow(ctx, `INSERT INTO runs(agent_id, kind, trigger, status, repo_url, target_id, snapshot_id, details, started_at, finished_at)
			VALUES($1,'vm-backup','manual','success','repo',$2,$3,$4,now(),now()) RETURNING id`,
			agentID, targetID, fmt.Sprintf("%064x", agentID), `{"guests":`+guests+`}`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	hvRun := backup(hv.a.ID, `[{"vmid":1000000001,"type":"vm","name":"web","platform":"hyperv","disks":2}]`)
	pveRun := backup(pve.a.ID, `[{"vmid":101,"type":"qemu","name":"deb","platform":"proxmox","disks":1},{"vmid":200,"type":"lxc","name":"ct","platform":"proxmox","disks":1}]`)

	admin := newClient(t, e)
	if !admin.login("admin", "admin-pass-123") {
		t.Fatal("login")
	}
	get := func(p string) string {
		_, _, body := admin.do("GET", p, nil)
		return body
	}

	// The form offers the other platforms only, marks agents that are too
	// old and leaves out the instant recovery datastores.
	page := get(fmt.Sprintf("/runs/%d", hvRun))
	for _, want := range []string{`id="cross-hypervisor"`, `name="kind" value="vm-cross"`, fmt.Sprintf(`value="proxmox:%d"`, pve.a.ID),
		fmt.Sprintf(`value="vmware:%d"`, hostID), `value="datastore1"`, `value="esx2"`, `/docs/restore#cross-hypervisor`, `data-confirm=`} {
		if !strings.Contains(page, want) {
			t.Errorf("run page lacks %s", want)
		}
	}
	for _, bad := range []string{fmt.Sprintf(`value="hyperv:%d"`, hv.a.ID), `backupzit-instant-1`, fmt.Sprintf(`value="proxmox:%d"`, rec.a.ID)} {
		if strings.Contains(page, bad) {
			t.Errorf("run page offers %s", bad)
		}
	}
	if !strings.Contains(page, fmt.Sprintf(`value="proxmox:%d" data-platform="proxmox" disabled`, old.a.ID)) {
		t.Error("the agent older than 0.74 is not disabled")
	}
	doc, err := xhtml.Parse(strings.NewReader(page))
	if err != nil {
		t.Fatal(err)
	}
	var res uicheck.Result
	uicheck.CheckPage(&res, fmt.Sprintf("/runs/%d", hvRun), doc, page)
	for _, p := range res.Problems {
		t.Error(p)
	}
	// The Proxmox backup: Hyper-V and VMware are offered, Proxmox not; the
	// container is not in the form's list.
	page = get(fmt.Sprintf("/runs/%d", pveRun))
	if !strings.Contains(page, fmt.Sprintf(`value="hyperv:%d"`, hv.a.ID)) || strings.Contains(page, fmt.Sprintf(`value="proxmox:%d" data-platform`, pve.a.ID)) {
		t.Error("cross targets of the Proxmox backup are wrong")
	}
	if p := get("/restore?type=vm"); !strings.Contains(p, "</html>") {
		t.Error("restore wizard broken")
	}

	post := func(run int64, v url.Values) string {
		t.Helper()
		v.Set("kind", "vm-cross")
		_, loc, _ := admin.do("POST", fmt.Sprintf("/runs/%d/restore", run), v)
		s, _ := url.QueryUnescape(loc)
		return s
	}
	runsBefore := func() int {
		var n int
		e.pool.QueryRow(ctx, `SELECT count(*) FROM runs WHERE kind='vm-restore'`).Scan(&n)
		return n
	}
	n0 := runsBefore()
	hvVM := "1000000001"
	for _, c := range []struct {
		name string
		run  int64
		v    url.Values
		want string
	}{
		{"same platform", hvRun, url.Values{"vmid": {hvVM}, "cross_target": {fmt.Sprintf("hyperv:%d", hv.a.ID)}}, "restore it with the VM restore above"},
		{"container", pveRun, url.Values{"vmid": {"200"}, "cross_target": {fmt.Sprintf("hyperv:%d", hv.a.ID)}}, "containers can only be restored to Proxmox VE"},
		{"old agent", hvRun, url.Values{"vmid": {hvVM}, "cross_target": {fmt.Sprintf("proxmox:%d", old.a.ID)}}, "update it to 0.74.0"},
		{"recovery agent", hvRun, url.Values{"vmid": {hvVM}, "cross_target": {fmt.Sprintf("proxmox:%d", rec.a.ID)}}, "recovery system"},
		{"not that platform", hvRun, url.Values{"vmid": {hvVM}, "cross_target": {fmt.Sprintf("proxmox:%d", proxy.a.ID)}}, "is not a Proxmox VE host"},
		{"no target", hvRun, url.Values{"vmid": {hvVM}, "cross_target": {"xen:1"}}, "Choose the host"},
		{"guest not in backup", hvRun, url.Values{"vmid": {"5"}, "cross_target": {fmt.Sprintf("proxmox:%d", pve.a.ID)}}, "not in this backup"},
		{"vmware controller on proxmox", hvRun, url.Values{"vmid": {hvVM}, "cross_target": {fmt.Sprintf("proxmox:%d", pve.a.ID)}, "controller": {"pvscsi"}}, "disk controller is not available on Proxmox VE"},
		{"vmxnet3 on proxmox", hvRun, url.Values{"vmid": {hvVM}, "cross_target": {fmt.Sprintf("proxmox:%d", pve.a.ID)}, "nic_model": {"vmxnet3"}}, "network adapter model is not available"},
		{"bad bridge", hvRun, url.Values{"vmid": {hvVM}, "cross_target": {fmt.Sprintf("proxmox:%d", pve.a.ID)}, "network": {"vmbr0,tag=5"}}, "bridge name"},
		{"bad proxmox name", hvRun, url.Values{"vmid": {hvVM}, "cross_target": {fmt.Sprintf("proxmox:%d", pve.a.ID)}, "name": {"a b"}}, "a DNS name"},
		{"proxmox name the agent refuses", hvRun, url.Values{"vmid": {hvVM}, "cross_target": {fmt.Sprintf("proxmox:%d", pve.a.ID)}, "name": {"web_01"}}, "a DNS name"},
		{"bridge longer than the agent takes", hvRun, url.Values{"vmid": {hvVM}, "cross_target": {fmt.Sprintf("proxmox:%d", pve.a.ID)}, "network": {"vmbr" + strings.Repeat("0", 20)}}, "bridge name"},
		{"unknown storage", hvRun, url.Values{"vmid": {hvVM}, "cross_target": {fmt.Sprintf("proxmox:%d", pve.a.ID)}, "storage": {"tank"}}, "not available on the chosen host"},
		{"unknown os", hvRun, url.Values{"vmid": {hvVM}, "cross_target": {fmt.Sprintf("proxmox:%d", pve.a.ID)}, "os": {"beos"}}, "unknown operating system"},
		{"dot hyper-v name", pveRun, url.Values{"vmid": {"101"}, "cross_target": {fmt.Sprintf("hyperv:%d", hv.a.ID)}, "name": {".."}}, "does not start with a dot"},
		{"bad switch", pveRun, url.Values{"vmid": {"101"}, "cross_target": {fmt.Sprintf("hyperv:%d", hv.a.ID)}, "network": {"ext$(calc)"}}, "virtual switch name"},
		{"bad port group", hvRun, url.Values{"vmid": {hvVM}, "cross_target": {fmt.Sprintf("vmware:%d", hostID)}, "network": {`VM "Net"`}}, "port group name"},
		{"unknown esxi host", hvRun, url.Values{"vmid": {hvVM}, "cross_target": {fmt.Sprintf("vmware:%d", hostID)}, "node": {"esx9"}}, "not part of vc1"},
		{"unknown datastore", hvRun, url.Values{"vmid": {hvVM}, "cross_target": {fmt.Sprintf("vmware:%d", hostID)}, "storage": {"nope"}}, "not available on the chosen host"},
		{"instant datastore", hvRun, url.Values{"vmid": {hvVM}, "cross_target": {fmt.Sprintf("vmware:%d", hostID)}, "storage": {"backupzit-instant-1"}}, "not available on the chosen host"},
	} {
		if loc := post(c.run, c.v); !strings.Contains(loc, "err=") || !strings.Contains(loc, c.want) {
			t.Errorf("%s: %s", c.name, loc)
		}
	}
	if n := runsBefore(); n != n0 {
		t.Fatalf("%d runs queued by refused requests", n-n0)
	}

	queued := func(loc string) server.Run {
		t.Helper()
		var id int64
		if _, err := fmt.Sscanf(loc, "/runs/%d", &id); err != nil {
			t.Fatalf("not queued: %s", loc)
		}
		r, err := e.store.GetRun(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	opts := func(r server.Run) api.VMRestore {
		var o api.VMRestore
		if err := json.Unmarshal(r.VMRestore, &o); err != nil {
			t.Fatal(err)
		}
		return o
	}

	// Hyper-V -> Proxmox VE.
	r := queued(post(hvRun, url.Values{"vmid": {hvVM}, "cross_target": {fmt.Sprintf("proxmox:%d", pve.a.ID)}, "name": {"web-pve"}, "storage": {"local-lvm"},
		"network": {"vmbr1"}, "controller": {"scsi"}, "nic_model": {"virtio"}, "keep_macs": {"on"}, "start": {"on"}, "os": {"windows"}}))
	o := opts(r)
	if r.Kind != api.KindVMRestore || r.AgentID != pve.a.ID || r.SnapshotID == "" || r.TargetID == nil || *r.TargetID != targetID {
		t.Errorf("run %+v", r)
	}
	if o.Target != "proxmox" || o.VMID != 1000000001 || o.NewVMID != -1 || o.Name != "web-pve" || o.Storage != "local-lvm" || o.Network != "vmbr1" ||
		o.Controller != "scsi" || o.NICModel != "virtio" || !o.KeepMACs || !o.Start || o.Overwrite || o.RemoveFirst || o.HVCluster || o.OS != "windows" {
		t.Errorf("options %+v", o)
	}
	if p := html.UnescapeString(get(fmt.Sprintf("/runs/%d", r.ID))); !strings.Contains(p, "Hyper-V → <b>Proxmox VE</b>") {
		t.Error("run page does not show the cross restore")
	}
	if p := html.UnescapeString(get("/runs")); !strings.Contains(p, "→ Proxmox VE") {
		t.Error("run list does not show the cross restore")
	}
	audit, _ := e.store.ListAudit(ctx, 20)
	found := false
	for _, x := range audit {
		found = found || (x.Action == "restore.vm-cross" && strings.Contains(x.Detail, "to proxmox"))
	}
	if !found {
		t.Error("no audit entry")
	}

	// Proxmox VE -> Hyper-V: a new VM on a cluster node becomes a role;
	// controller and adapter model do not apply.
	r = queued(post(pveRun, url.Values{"vmid": {"101"}, "cross_target": {fmt.Sprintf("hyperv:%d", hv.a.ID)}, "storage": {`D:\VMs`}, "network": {"External"}}))
	if o := opts(r); r.AgentID != hv.a.ID || o.Target != "hyperv" || !o.HVCluster || o.Storage != `D:\VMs` || o.Network != "External" || o.KeepMACs {
		t.Errorf("hyper-v run %+v %+v", r, o)
	}
	if loc := post(pveRun, url.Values{"vmid": {"101"}, "cross_target": {fmt.Sprintf("hyperv:%d", hv.a.ID)}, "controller": {"scsi"}}); !strings.Contains(loc, "err=") {
		t.Errorf("controller for Hyper-V accepted: %s", loc)
	}

	// Hyper-V -> VMware: the proxy agent gets the connection with the run.
	r = queued(post(hvRun, url.Values{"vmid": {hvVM}, "cross_target": {fmt.Sprintf("vmware:%d", hostID)}, "storage": {"datastore1"}, "node": {"esx2"},
		"network": {"VM Network"}, "controller": {"pvscsi"}, "nic_model": {"vmxnet3"}}))
	if o := opts(r); r.AgentID != proxy.a.ID || o.Target != "vmware" || o.Node != "esx2" || o.Storage != "datastore1" || o.Controller != "pvscsi" || o.NICModel != "vmxnet3" {
		t.Errorf("vmware run %+v %+v", r, o)
	}
	poll := func(en enrolled, version string) *api.Run {
		b, _ := json.Marshal(api.PollRequest{Hostname: en.a.Hostname, OS: "Linux", Arch: "amd64", Version: version})
		req, _ := http.NewRequest("POST", e.ts.URL+api.PathPoll, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+en.cfg.AgentUUID+":"+en.cfg.Secret)
		resp, err := e.ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var pr api.PollResponse
		json.NewDecoder(resp.Body).Decode(&pr)
		return pr.Run
	}
	if ar := poll(proxy, "0.74.0"); ar == nil || ar.ID != r.ID || ar.VMware == nil || ar.VMware.Name != "vc1" || ar.VMRestore == nil || ar.VMRestore.Target != "vmware" || ar.SnapshotID == "" {
		t.Fatalf("run for the proxy: %+v", ar)
	}

	// An agent that went back to an older version (or a run queued another
	// way) is refused when it fetches the run, not restored the old way.
	var oldRun int64
	o2, _ := json.Marshal(api.VMRestore{VMID: 1000000001, Target: "proxmox", NewVMID: -1})
	e.pool.QueryRow(ctx, `INSERT INTO runs(agent_id, kind, trigger, repo_url, target_id, snapshot_id, vm_restore) VALUES($1,'vm-restore','manual','repo',$2,$3,$4) RETURNING id`,
		old.a.ID, targetID, strings.Repeat("ab", 32), o2).Scan(&oldRun)
	if ar := poll(old, "0.73.1"); ar != nil {
		t.Fatalf("old agent got the cross restore: %+v", ar)
	}
	if rr, _ := e.store.GetRun(ctx, oldRun); rr.Status != api.StatusFailed || !strings.Contains(rr.Message, "0.74.0") {
		t.Errorf("old agent's run: %s %s", rr.Status, rr.Message)
	}
}
