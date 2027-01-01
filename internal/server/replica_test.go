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

func TestReplication(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	target, _ := e.store.CreateTarget(ctx, server.Target{Name: "local", Kind: "local", URL: t.TempDir()})
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	cfg, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test")
	if err != nil {
		t.Fatal(err)
	}
	inv := `{"node":"pve","guests":[{"vmid":100,"name":"web","type":"qemu","node":"pve","status":"running"},{"vmid":1100,"name":"web-replica","type":"qemu","node":"pve","status":"stopped"}],"storage":["local-lvm","ceph"]}`
	call := func(method, p string, body any, out any) int {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest(method, e.ts.URL+p, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+cfg.AgentUUID+":"+cfg.Secret)
		resp, err := e.ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if out != nil {
			json.NewDecoder(resp.Body).Decode(out)
		}
		return resp.StatusCode
	}
	poll := func() *api.Run {
		var pr api.PollResponse
		call("POST", api.PathPoll, api.PollRequest{Hostname: "pve", Version: "test", Hypervisor: json.RawMessage(inv)}, &pr)
		return pr.Run
	}
	finish := func(id int64, res api.RunResult) {
		if c := call("POST", fmt.Sprintf("%s%d/finish", api.PathRunsPrefix, id), res, nil); c != 200 {
			t.Fatalf("finish run %d: %d", id, c)
		}
	}
	poll()
	agents, _ := e.store.ListAgents(ctx)
	a := agents[0]

	form := url.Values{"name": {"vms"}, "kind": {"vm"}, "agent_id": {fmt.Sprint(a.ID)}, "target_id": {fmt.Sprint(target)}, "vm_mode": {"selected"},
		"vms": {"100"}, "sched_kind": {"manual"}, "replicate": {"on"}, "replica_agent": {fmt.Sprint(a.ID)}, "replica_storage": {"nfs"}}
	if _, loc, _ := admin.do("POST", "/jobs", form); !strings.Contains(loc, "err=") {
		t.Error("replica storage that the node lacks accepted")
	}
	form.Set("replica_storage", "ceph")
	if _, loc, _ := admin.do("POST", "/jobs", form); !strings.Contains(loc, "msg=") {
		t.Fatalf("create job: %s", loc)
	}
	jobs, _ := e.store.ListJobs(ctx)
	j := jobs[0]
	if j.Options.ReplicaAgentID != a.ID || j.Options.ReplicaStorage != "ceph" {
		t.Fatalf("replica options: %+v", j.Options)
	}

	backup := func(snap string) int64 {
		id, err := e.store.QueueBackup(ctx, j.ID, "manual")
		if err != nil {
			t.Fatal(err)
		}
		if r := poll(); r == nil || r.ID != id {
			t.Fatalf("backup run: %+v", r)
		}
		finish(id, api.RunResult{Status: api.StatusSuccess, SnapshotID: snap,
			Details: json.RawMessage(`{"guests":[{"vmid":100,"type":"qemu","name":"web","disks":1,"platform":"proxmox"}]}`)})
		return id
	}
	snap1, snap2 := strings.Repeat("a1", 32), strings.Repeat("b2", 32)
	backup(snap1)
	r := poll()
	if r == nil || r.Kind != api.KindVMReplica || r.SnapshotID != snap1 || r.Replica == nil || r.Replica.Storage != "ceph" || len(r.Replica.Guests) != 0 {
		t.Fatalf("first replication run: %+v", r)
	}
	finish(r.ID, api.RunResult{Status: api.StatusSuccess,
		Details: json.RawMessage(`{"replicas":[{"vmid":100,"replica_vmid":1100,"name":"web-replica","created":true,"snapshot":"` + snap1 + `"}]}`)})

	backup(snap2)
	r = poll()
	if r == nil || r.Kind != api.KindVMReplica || r.SnapshotID != snap2 || len(r.Replica.Guests) != 1 ||
		r.Replica.Guests[0] != (api.ReplicaState{VMID: 100, ReplicaVMID: 1100, SnapshotID: snap1}) {
		t.Fatalf("second replication run: %+v", r)
	}
	// A failed update keeps the replica but forgets which backup it holds.
	finish(r.ID, api.RunResult{Status: api.StatusFailed, Message: "x",
		Details: json.RawMessage(`{"replicas":[{"vmid":100,"replica_vmid":1100,"name":"web-replica","error":"write failed"}]}`)})

	// Overview: the job list names the protected VMs, the job page lists them.
	if _, _, list := admin.do("GET", "/jobs", nil); !strings.Contains(list, "1 VM: web") || !strings.Contains(list, ">Virtual machines <small>1</small>") {
		t.Error("job list lacks the protected VMs or the kind filter")
	}
	if _, _, dash := admin.do("GET", "/", nil); !strings.Contains(dash, "VMs protected") || !strings.Contains(dash, `class="health`) || !strings.Contains(dash, "Replication") {
		t.Error("dashboard lacks the protection counts, health banner or readable run kinds")
	}
	_, _, body := admin.do("GET", fmt.Sprintf("/jobs/%d", j.ID), nil)
	if !strings.Contains(body, "Protected VMs") || !strings.Contains(body, "Restore points") {
		t.Error("job page lacks the protected VMs")
	}
	if !strings.Contains(body, "Replicas") || !strings.Contains(body, "web-replica") || !strings.Contains(body, "write failed") || !strings.Contains(body, "Start replica") {
		t.Error("job page lacks the replicas")
	}
	// The update failed: only with the tick.
	start := func(v url.Values) string {
		_, loc, _ := admin.do("POST", fmt.Sprintf("/jobs/%d/replica-start", j.ID), v)
		return loc
	}
	if !strings.Contains(body, "parts of two backups") || strings.Contains(body, "It was started before") {
		t.Error("the job page does not ask about the unfinished update")
	}
	if loc := start(url.Values{"vmid": {"100"}}); strings.Contains(loc, "/runs/") || !strings.Contains(loc, "err=") {
		t.Fatalf("start after a failed update without the tick: %s", loc)
	}
	if loc := start(url.Values{"vmid": {"100"}, "anyway": {"on"}}); !strings.Contains(loc, "/runs/") {
		t.Fatalf("start replica: %s", loc)
	}
	r = poll()
	if r != nil && (r.Replica == nil || !r.Replica.Ask || !r.Replica.Confirmed) {
		t.Errorf("the agent does not learn of the tick: %+v", r.Replica)
	}
	if r == nil || r.Kind != api.KindVMReplicaStart || r.Replica == nil || len(r.Replica.Guests) != 1 || r.Replica.Guests[0].ReplicaVMID != 1100 {
		t.Fatalf("replica start run: %+v", r)
	}
	finish(r.ID, api.RunResult{Status: api.StatusSuccess})
	if _, _, body := admin.do("GET", fmt.Sprintf("/jobs/%d", j.ID), nil); !strings.Contains(body, "It was started before") || strings.Contains(body, "parts of two backups") {
		t.Error("the job page does not say that the replica was started before")
	}
	snap3, snap4 := strings.Repeat("c3", 32), strings.Repeat("d4", 32)
	backup(snap3)
	if r = poll(); r == nil || r.Kind != api.KindVMReplica || r.Replica.Guests[0].SnapshotID != "" {
		t.Fatalf("replication after a failed update: %+v", r)
	}
	finish(r.ID, api.RunResult{Status: api.StatusSuccess,
		Details: json.RawMessage(`{"replicas":[{"vmid":100,"replica_vmid":1100,"name":"web-replica","snapshot":"` + snap3 + `"}]}`)})
	backup(snap4)
	// The start is queued just before the agent takes the update: an agent that
	// cannot keep the two apart (here of an unknown version) gets it afterwards,
	// and while the update runs the page says so.
	startLoc := start(url.Values{"vmid": {"100"}})
	if !strings.Contains(startLoc, "/runs/") {
		t.Fatalf("start before the update: %s", startLoc)
	}
	if r = poll(); r == nil || r.Kind != api.KindVMReplica || r.Replica.Guests[0].SnapshotID != snap3 {
		t.Fatalf("incremental replication: %+v", r)
	}
	if other := poll(); other != nil {
		t.Fatalf("handed out beside the running update: %+v", other)
	}
	if loc := start(url.Values{"vmid": {"100"}}); !strings.Contains(loc, "updated") || strings.Contains(loc, "/runs/") {
		t.Errorf("start during the update: %s", loc)
	}
	finish(r.ID, api.RunResult{Status: api.StatusSuccess,
		Details: json.RawMessage(`{"replicas":[{"vmid":100,"replica_vmid":1100,"name":"web-replica","snapshot":"` + snap4 + `"}]}`)})
	if r = poll(); r == nil || r.Kind != api.KindVMReplicaStart || r.Replica.Confirmed {
		t.Fatalf("the start after the update: %+v", r)
	}
	finish(r.ID, api.RunResult{Status: api.StatusFailed, Message: "not started"})
	if _, _, body := admin.do("GET", fmt.Sprintf("/jobs/%d", j.ID), nil); strings.Contains(body, "It was started before") {
		t.Error("a start that failed counts as started")
	}
	// The same start refused by an agent that can tell: it was handed out beside
	// an update that succeeded afterwards, or the replica was in use. Neither
	// says anything against what the replica holds.
	holds := func() string {
		_, _, body := admin.do("GET", fmt.Sprintf("/jobs/%d", j.ID), nil)
		if strings.Contains(body, `name="anyway"`) {
			return "asks"
		}
		return "holds"
	}
	if got := holds(); got != "asks" {
		t.Errorf("after a start that failed: %s", got)
	}
	replicaRow := func(kind, status, details, ago string) {
		t.Helper()
		if _, err := e.pool.Exec(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, repo_url, status, vm_restore, details, finished_at)
			VALUES($1,$2,$3,'manual','',$4,CASE WHEN $3='vm-replica-start' THEN '{"guests":[{"vmid":100,"replica_vmid":1100}]}'::jsonb END,NULLIF($5,'')::jsonb, now()+$6::interval)`,
			a.ID, j.ID, kind, status, details, ago); err != nil {
			t.Fatal(err)
		}
	}
	updated := `{"replicas":[{"vmid":100,"replica_vmid":1100,"name":"web-replica","snapshot":"` + snap4 + `"}]}`
	replicaRow("vm-replica", "success", updated, "1 minute")
	replicaRow("vm-replica-start", "failed", "", "30 seconds") // finished before the update
	if got := holds(); got != "holds" {
		t.Errorf("a start refused during the update: %s", got)
	}
	replicaRow("vm-replica-start", "failed", `{"replica_busy":true}`, "2 minutes")
	if got := holds(); got != "holds" {
		t.Errorf("a start refused because the replica was in use: %s", got)
	}
	replicaRow("vm-replica-start", "failed", "", "3 minutes")
	if got := holds(); got != "asks" {
		t.Errorf("a start that failed after the update: %s", got)
	}
	snap5 := strings.Repeat("f6", 32)
	backup(snap5)
	if r = poll(); r == nil || r.Kind != api.KindVMReplica {
		t.Fatalf("replication: %+v", r)
	}
	finish(r.ID, api.RunResult{Status: api.StatusSuccess,
		Details: json.RawMessage(`{"replicas":[{"vmid":100,"replica_vmid":1100,"name":"web-replica","snapshot":"` + snap5 + `"}]}`)})

	// H-6: a failover start after a successful update forgets the backup the
	// replica holds, so the next update compares every block.
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/jobs/%d/replica-start", j.ID), url.Values{"vmid": {"100"}}); !strings.Contains(loc, "/runs/") {
		t.Fatalf("start replica: %s", loc)
	}
	if r = poll(); r == nil || r.Kind != api.KindVMReplicaStart {
		t.Fatalf("replica start run: %+v", r)
	}
	finish(r.ID, api.RunResult{Status: api.StatusSuccess})
	backup(strings.Repeat("e5", 32))
	if r = poll(); r == nil || r.Kind != api.KindVMReplica || r.Replica.Guests[0].SnapshotID != "" {
		t.Fatalf("replication after a failover start still sends the old backup: %+v", r)
	}
}
