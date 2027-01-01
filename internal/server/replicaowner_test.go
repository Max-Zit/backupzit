package server_test

import (
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/server"
)

// The replicas of a removed agent belong to the agent that enrolled on its
// computer, not to any that reports its name.
func TestReplicaOfRemovedAgent(t *testing.T) {
	x := newFixF(t)
	job, err := x.store.CreateJob(x.ctx, server.Job{AgentID: x.agentID, TargetID: x.target, Name: "vms", Paths: []string{"/data"}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	node := x.id(t, `INSERT INTO agents(uuid, secret_hash, hostname, repo_dir, os, arch, version, enroll_hostname, removed_at)
		VALUES('u-old','\x00','pve2','pve2_old','Linux','amd64','0.88.0','pve2',now()) RETURNING id`)
	x.exec(t, `INSERT INTO runs(agent_id, job_id, kind, trigger, status, repo_url, finished_at, details)
		VALUES($1,$2,'vm-replica','after-backup','success','r',now(),'{"replicas":[{"vmid":101,"replica_vmid":9101,"name":"web-replica","snapshot":"aa"}]}')`, node, job)
	token, _, _ := x.store.CreateEnrollmentToken(x.ctx, time.Hour)
	if _, err := agent.Enroll(x.ctx, x.ts.URL, token, x.fp, "0.88.0"); err != nil {
		t.Fatal(err)
	}
	other := x.id(t, `SELECT max(id) FROM agents`)
	x.exec(t, `UPDATE agents SET hostname='pve2', enroll_hostname='office-pc' WHERE id=$1`, other)
	if id, err := x.store.QueueReplicaStart(x.ctx, job, 101, false); err == nil {
		t.Errorf("start %d went to an agent that only took the name", id)
	}
	x.exec(t, `UPDATE agents SET enroll_hostname='PVE2' WHERE id=$1`, other)
	id, err := x.store.QueueReplicaStart(x.ctx, job, 101, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := x.id(t, `SELECT agent_id FROM runs WHERE id=$1`, id); got != other {
		t.Errorf("start on agent %d, want %d", got, other)
	}
}
