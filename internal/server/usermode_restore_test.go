package server_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// 0.76 L3: restores and replicas on an agent in user mode (#161) are
// refused when they are queued, like the other restores: a restore from
// another hypervisor, a VMware restore and instant recovery through the
// host's proxy, finishing an instant VM and Proxmox replicas. A run queued
// before is failed with the reason before the console prepares it.
func TestUserModeVMRestoresRefused(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	targetID, _ := e.store.CreateTarget(ctx, server.Target{Name: "local", Kind: "local", URL: t.TempDir()})
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	enroll := func(host, inv string) (server.Agent, *agent.Config) {
		cfg, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test")
		if err != nil {
			t.Fatal(err)
		}
		agents, _ := e.store.ListAgents(ctx)
		for _, a := range agents {
			if a.UUID == cfg.AgentUUID {
				req := api.PollRequest{Hostname: host, OS: "Linux", Version: "0.76.0"}
				if inv != "" {
					req.Hypervisor = json.RawMessage(inv)
				}
				if err := e.store.TouchAgent(ctx, a.ID, req, ""); err != nil {
					t.Fatal(err)
				}
				a, _ = e.store.GetAgent(ctx, a.ID)
				return a, cfg
			}
		}
		t.Fatal("agent missing")
		return server.Agent{}, nil
	}
	pve, _ := enroll("pve1", `{"node":"pve1","guests":[{"vmid":101,"name":"deb","type":"qemu","node":"pve1","status":"running"}],"storage":["local-lvm"]}`)
	pve2, _ := enroll("pve2", `{"node":"pve2","guests":[],"storage":["local-lvm"]}`)
	proxy, proxyCfg := enroll("proxy", "")
	vcInv, _ := json.Marshal(map[string]any{"platform": "vmware", "node": "vc1", "version": "vCenter Server 8.0", "guests": []any{},
		"storage": []string{"datastore1"}, "hosts": []string{"esx1"}})
	hostID, err := e.store.CreateVMwareHost(ctx, server.VMwareHost{Name: "vc1", Address: "vc1.lab", Username: "u", Password: "p",
		ProxyAgentID: &proxy.ID, RepoDir: "esxi-vc1", Inventory: vcInv, Version: "vCenter Server 8.0"})
	if err != nil {
		t.Fatal(err)
	}
	insertRun := func(agentID int64, kind, status, details string, jobID *int64) int64 {
		var id int64
		if err := e.pool.QueryRow(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, status, repo_url, target_id, snapshot_id, details, started_at, finished_at)
			VALUES($1,$2,$3,'manual',$4,'repo',$5,$6,$7,now(),now()) RETURNING id`,
			agentID, jobID, kind, status, targetID, fmt.Sprintf("%064x", agentID), details).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	hvRun := insertRun(pve2.ID, "vm-backup", "success", `{"guests":[{"vmid":1000000001,"type":"vm","name":"web","platform":"hyperv","disks":1}]}`, nil)
	vmwRun := insertRun(proxy.ID, "vm-backup", "success", `{"guests":[{"vmid":7,"type":"vm","name":"mail","platform":"vmware","disks":1}]}`, nil)
	// A Proxmox VM job that replicates to pve2, set up while pve2 had root.
	jobID, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobVM, AgentID: pve.ID, TargetID: targetID, Name: "vms", Paths: []string{"101"}, Enabled: true,
		Options: server.JobOptions{ReplicaAgentID: pve2.ID}})
	if err != nil {
		t.Fatal(err)
	}
	pveRun := insertRun(pve.ID, "vm-backup", "success", `{"guests":[{"vmid":101,"type":"qemu","name":"deb","platform":"proxmox","disks":1}]}`, &jobID)
	instantRun := insertRun(pve2.ID, "vm-instant", "success", `{"instant_vmid":150,"node":"pve2","name":"web","state":"running"}`, nil)

	// Now the agents run without root.
	if _, err := e.pool.Exec(ctx, `UPDATE agents SET user_mode=true WHERE id = ANY($1)`, []int64{pve2.ID, proxy.ID}); err != nil {
		t.Fatal(err)
	}
	admin := newClient(t, e)
	if !admin.login("admin", "admin-pass-123") {
		t.Fatal("login")
	}
	n0 := func() int {
		var n int
		e.pool.QueryRow(ctx, `SELECT count(*) FROM runs WHERE status='queued'`).Scan(&n)
		return n
	}()
	for _, target := range []string{fmt.Sprintf("proxmox:%d", pve2.ID), fmt.Sprintf("vmware:%d", hostID)} {
		_, loc, _ := admin.do("POST", fmt.Sprintf("/runs/%d/restore", hvRun), url.Values{"kind": {"vm-cross"}, "vmid": {"1000000001"}, "cross_target": {target}})
		if s, _ := url.QueryUnescape(loc); !strings.Contains(s, "user mode") {
			t.Errorf("cross restore to %s: %s", target, s)
		}
	}
	if _, err := e.store.QueueVMwareRestore(ctx, vmwRun, hostID, api.VMRestore{VMID: 7, NewVMID: -1}); err == nil || !strings.Contains(err.Error(), "user mode") {
		t.Errorf("VMware restore: %v", err)
	}
	if _, err := e.store.QueueVMwareInstant(ctx, vmwRun, hostID, api.VMRestore{VMID: 7, Name: "mail-instant"}); err == nil || !strings.Contains(err.Error(), "user mode") {
		t.Errorf("VMware instant recovery: %v", err)
	}
	for _, finish := range []bool{false, true} {
		if _, err := e.store.QueueInstantEnd(ctx, instantRun, finish, "local-lvm"); err == nil || !strings.Contains(err.Error(), "user mode") {
			t.Errorf("instant end (finish %v): %v", finish, err)
		}
	}
	b, _ := e.store.GetRun(ctx, pveRun)
	if _, err := e.store.QueueReplica(ctx, b); err == nil || !strings.Contains(err.Error(), "user mode") {
		t.Errorf("replica: %v", err)
	}
	if _, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobVM, AgentID: pve.ID, TargetID: targetID, Name: "vms2", Paths: []string{"101"},
		Options: server.JobOptions{ReplicaAgentID: pve2.ID}}); err == nil {
		t.Error("job replicating to an agent in user mode saved")
	}
	var queued int
	e.pool.QueryRow(ctx, `SELECT count(*) FROM runs WHERE status='queued'`).Scan(&queued)
	if queued != n0 {
		t.Fatalf("%d runs queued by refused requests", queued-n0)
	}

	// A VMware restore queued before the proxy reported user mode fails
	// with the reason (not with what preparing it would have said).
	var stale int64
	if err := e.pool.QueryRow(ctx, `INSERT INTO runs(agent_id, kind, trigger, repo_url, target_id, snapshot_id, vm_restore, vmware_host_id)
		VALUES($1,'vm-restore','manual','repo',NULL,$2,'{"vmid":7,"new_vmid":-1}',$3) RETURNING id`, proxy.ID, fmt.Sprintf("%064x", proxy.ID), hostID).Scan(&stale); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(api.PollRequest{Hostname: "proxy", OS: "Linux", Version: "0.76.0", UserMode: true, Parallel: true, ReportsRuns: true})
	req, _ := http.NewRequest("POST", e.ts.URL+api.PathPoll, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+proxyCfg.AgentUUID+":"+proxyCfg.Secret)
	resp, err := e.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var pr api.PollResponse
	_ = json.NewDecoder(resp.Body).Decode(&pr)
	resp.Body.Close()
	if pr.Run != nil {
		t.Fatalf("run %d handed to an agent in user mode", pr.Run.ID)
	}
	if r, _ := e.store.GetRun(ctx, stale); r.Status != "failed" || !strings.Contains(r.Message, "user mode") {
		t.Errorf("queued VMware restore: %s %q", r.Status, r.Message)
	}
}

// 0.76 L4: an agent that reports user mode loses its hypervisor inventory
// at once (also one it reports with the same poll): no stale Proxmox VE
// guests or storage are offered for VM jobs, restores or restore tests.
// Installed as root again, its next report brings it back.
func TestUserModeDropsHypervisorInventory(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	creds, err := e.store.EnrollAgent(ctx, api.EnrollRequest{Token: token, Hostname: "pve1", OS: "Debian GNU/Linux 12", Arch: "amd64", Version: "0.76.0"})
	if err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	var id int64
	for _, a := range agents {
		if a.UUID == creds.AgentUUID {
			id = a.ID
		}
	}
	inv := json.RawMessage(`{"node":"pve1","guests":[{"vmid":101,"name":"deb","type":"qemu","node":"pve1","status":"running"}],"storage":["local-lvm"]}`)
	if err := e.store.TouchAgent(ctx, id, api.PollRequest{Hostname: "pve1", Hypervisor: inv}, ""); err != nil {
		t.Fatal(err)
	}
	if a, _ := e.store.GetAgent(ctx, id); a.PVE() == nil || a.HypervisorAt == nil {
		t.Fatal("inventory of the root agent not stored")
	}
	if err := e.store.TouchAgent(ctx, id, api.PollRequest{Hostname: "pve1", UserMode: true, Hypervisor: inv}, ""); err != nil {
		t.Fatal(err)
	}
	if a, _ := e.store.GetAgent(ctx, id); a.PVE() != nil || len(a.Hypervisor) != 0 || a.HypervisorAt != nil {
		t.Errorf("agent in user mode kept its hypervisor inventory: %s %v", a.Hypervisor, a.HypervisorAt)
	}
	if err := e.store.TouchAgent(ctx, id, api.PollRequest{Hostname: "pve1", Hypervisor: inv}, ""); err != nil {
		t.Fatal(err)
	}
	if a, _ := e.store.GetAgent(ctx, id); a.PVE() == nil {
		t.Error("inventory not stored again after root")
	}
}
