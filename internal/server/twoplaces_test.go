package server_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// A job whose computer was connected to another agent has database backups
// in two repositories: the logs of one do not belong to a full backup in
// the other, and logs start only once the repository has a full backup.
func TestSQLLogsStayWithTheirRepository(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := e.store.EnrollAgent(ctx, api.EnrollRequest{Token: token, Hostname: "db1", OS: "windows", Arch: "amd64", Version: "0.85.0"}); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	a := agents[0]
	target, _ := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: "/srv/backups"})
	job, err := e.store.CreateJob(ctx, server.Job{AgentID: a.ID, TargetID: target, Name: "sql", Kind: server.JobSQL, Paths: []string{"shop"}, Enabled: true,
		Options: server.JobOptions{SQLLogMinutes: 15}})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-5 * time.Hour).UTC().Truncate(time.Second)
	n := 0
	add := func(kind, repoURL, first, last string) (int64, time.Time) {
		t.Helper()
		n++
		at = at.Add(10 * time.Minute)
		details := fmt.Sprintf(`{"sql":{"kind":%q,"databases":[{"name":"shop","first_lsn":%q,"last_lsn":%q,"finish":%q}]}}`,
			map[string]string{"sql-backup": "full", "sql-log": "log"}[kind], first, last, at.Format(time.RFC3339))
		var id int64
		if err := e.pool.QueryRow(ctx, `INSERT INTO runs(agent_id, job_id, target_id, repo_url, kind, status, trigger, snapshot_id, details, queued_at, started_at, finished_at)
			VALUES($1,$2,$3,$4,$5,'success','schedule',$6,$7,$8,$8,$8) RETURNING id`, a.ID, job, target, repoURL, kind, fmt.Sprintf("%064d", n), json.RawMessage(details), at).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id, at
	}
	until := func(full int64) time.Time {
		t.Helper()
		run, err := e.store.GetRun(ctx, full)
		if err != nil {
			t.Fatal(err)
		}
		p := e.store.SQLRestorePointsForTest(ctx, run)
		if len(p) != 1 {
			t.Fatalf("restore points: %+v", p)
		}
		return p[0].LogUntil.UTC()
	}
	full, _ := add("sql-backup", "/srv/backups/before", "100", "200")
	_, last := add("sql-log", "/srv/backups/before", "200", "300")
	if ids, err := e.store.QueueDueSQLLogs(ctx, time.Now()); err != nil || len(ids) != 0 {
		t.Errorf("log backup queued for a repository without a full backup: %v %v", ids, err)
	}
	add("sql-log", "/srv/backups/"+a.RepoDir, "300", "400")
	if got := until(full); !got.Equal(last) {
		t.Errorf("logs of the full backup reach %v, want %v", got, last)
	}
	add("sql-backup", "/srv/backups/"+a.RepoDir, "300", "400")
	if ids, err := e.store.QueueDueSQLLogs(ctx, time.Now()); err != nil || len(ids) != 1 {
		t.Errorf("log backups after the full one: %v %v", ids, err)
	}
	// Rotating USB disks: the label can be a pattern, the folder counts.
	usb, _ := add("sql-backup", "usb://BACKUP1/db1", "500", "600")
	_, last = add("sql-log", "usb://BACKUP*/db1", "600", "700")
	add("sql-log", "usb://BACKUP1/other", "700", "800")
	if got := until(usb); !got.Equal(last) {
		t.Errorf("logs on USB disks reach %v, want %v", got, last)
	}
}

// Each node knows its own replicas only: after a change of the replica node
// the new one creates its own, and Start replica goes to the node with one.
func TestReplicasBelongToTheirNode(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	node := func(name, guests string) server.Agent {
		t.Helper()
		token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
		if _, err := e.store.EnrollAgent(ctx, api.EnrollRequest{Token: token, Hostname: name, OS: "linux", Arch: "amd64", Version: "0.85.0"}); err != nil {
			t.Fatal(err)
		}
		agents, _ := e.store.ListAgents(ctx)
		for _, a := range agents {
			if a.Hostname == name {
				if err := e.store.TouchAgent(ctx, a.ID, api.PollRequest{Hostname: name, OS: "linux", Version: "0.85.0",
					Hypervisor: json.RawMessage(fmt.Sprintf(`{"node":%q,"guests":[%s],"storage":["local"]}`, name, guests))}, ""); err != nil {
					t.Fatal(err)
				}
				return a
			}
		}
		t.Fatal("no agent")
		return server.Agent{}
	}
	src := node("pve1", `{"vmid":100,"name":"web","node":"pve1","type":"qemu"}`)
	old := node("pve2", `{"vmid":1100,"name":"web-replica","node":"pve2","type":"qemu"}`)
	now := node("pve3", ``)
	target, err := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: "/srv/backups"})
	if err != nil {
		t.Fatal(err)
	}
	job, err := e.store.CreateJob(ctx, server.Job{AgentID: src.ID, TargetID: target, Name: "vms", Kind: server.JobVM, Paths: []string{"100"}, Enabled: true,
		Options: server.JobOptions{ReplicaAgentID: now.ID}})
	if err != nil {
		t.Fatal(err)
	}
	snap := strings.Repeat("ab", 32)
	run := func(agent int64, status, details string) int64 {
		t.Helper()
		var id int64
		if err := e.pool.QueryRow(ctx, `INSERT INTO runs(agent_id, job_id, target_id, repo_url, kind, status, trigger, snapshot_id, details, finished_at)
			VALUES($1,$2,$3,'/srv/backups/r','vm-replica',$4,'after-backup',$5,NULLIF($6,'')::jsonb, now()) RETURNING id`, agent, job, target, status, snap, details).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	replica := func(id int) string {
		return fmt.Sprintf(`{"replicas":[{"vmid":100,"replica_vmid":%d,"name":"web-replica","snapshot":%q}]}`, id, snap)
	}
	sent := func(agent int64) []api.ReplicaState {
		t.Helper()
		ar, err := e.srv.ToAPIRunForTest(ctx, run(agent, "queued", ""))
		if err != nil {
			t.Fatal(err)
		}
		return ar.Replica.Guests
	}
	startedOn := func() int64 {
		t.Helper()
		id, err := e.store.QueueReplicaStart(ctx, job, 100, true)
		if err != nil {
			t.Fatal(err)
		}
		r, _ := e.store.GetRun(ctx, id)
		if _, err := e.pool.Exec(ctx, `DELETE FROM runs WHERE id=$1`, id); err != nil {
			t.Fatal(err)
		}
		return r.AgentID
	}
	run(old.ID, "success", replica(1100))
	if g := sent(now.ID); len(g) != 0 {
		t.Errorf("the new node is told of the other node's replica: %+v", g)
	}
	if g := sent(old.ID); len(g) != 1 || g[0].ReplicaVMID != 1100 || g[0].SnapshotID != snap {
		t.Errorf("the node of the replica gets %+v", g)
	}
	run(now.ID, "failed", `{"replicas":[{"vmid":100,"name":"web","error":"no space"}]}`)
	if got := startedOn(); got != old.ID {
		t.Errorf("replica started on agent %d, it is on %d", got, old.ID)
	}
	// Failures from before 0.86 name the replica of the other node.
	run(now.ID, "failed", `{"replicas":[{"vmid":100,"replica_vmid":1100,"name":"web","error":"replica 1100 is on node pve2"}]}`)
	if g := sent(now.ID); len(g) != 0 {
		t.Errorf("after failed updates of the other node's replica: %+v", g)
	}
	// A failed update on its own node names the original: the replica keeps
	// its name, by which it is found once it was moved.
	run(old.ID, "failed", `{"replicas":[{"vmid":100,"replica_vmid":1100,"name":"web","error":"storage away"}]}`)
	// Moved to the new node in Proxmox VE: used on, every block compared.
	if err := e.store.TouchAgent(ctx, now.ID, api.PollRequest{Hypervisor: json.RawMessage(`{"node":"pve3","guests":[{"vmid":1100,"name":"web-replica","node":"pve3","type":"qemu"}],"storage":[]}`)}, ""); err != nil {
		t.Fatal(err)
	}
	if g := sent(now.ID); len(g) != 1 || g[0].ReplicaVMID != 1100 || g[0].SnapshotID != "" {
		t.Errorf("after the replica was moved: %+v", g)
	}
	run(now.ID, "success", replica(1200))
	if g := sent(now.ID); len(g) != 1 || g[0].ReplicaVMID != 1200 {
		t.Errorf("the new node's own replica: %+v", g)
	}
	if got := startedOn(); got != now.ID {
		t.Errorf("replica started on agent %d, the job's node is %d", got, now.ID)
	}
	// The computer was enrolled again: its replicas are known on.
	again := node("PVE3", ``)
	if _, err := e.pool.Exec(ctx, `UPDATE agents SET removed_at=now() WHERE id=$1`, now.ID); err != nil {
		t.Fatal(err)
	}
	if g := sent(again.ID); len(g) != 1 || g[0].ReplicaVMID != 1200 {
		t.Errorf("after the node was enrolled again: %+v", g)
	}
}
