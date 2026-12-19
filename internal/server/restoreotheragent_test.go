package server_test

import (
	"testing"

	"github.com/max-zit/backupzit/internal/server"
)

// 0.78 review S4: a restore run tells the agent when it restores files of
// another agent's backup (also at the original location), so that it
// leaves out setuid/setgid bits and device nodes; a restore on the
// backed-up agent itself does not; a copy counts for the copied job's
// agent.
func TestRestoreOnOtherAgentFlag(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	target, err := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	var src, other int64
	for uuid, id := range map[string]*int64{"src-1": &src, "other-1": &other} {
		if err := e.pool.QueryRow(ctx, `INSERT INTO agents(uuid, secret_hash, hostname, repo_dir, os, arch, version, last_seen_at)
			VALUES($1, 'x', $1, $1, 'linux', 'amd64', '1', now()) RETURNING id`, uuid).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	var jobID, copyJobID int64
	if err := e.pool.QueryRow(ctx, `INSERT INTO jobs(agent_id, target_id, name, paths, schedule, enabled, kind)
		VALUES($1, $2, 'docs', ARRAY['/data'], '', true, 'files') RETURNING id`, src, target).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	// A copy job run by the other agent (as the console may assign it).
	if err := e.pool.QueryRow(ctx, `INSERT INTO jobs(agent_id, target_id, name, paths, schedule, enabled, kind, source_job_id)
		VALUES($1, $2, 'docs copy', ARRAY[]::text[], '', true, 'copy', $3) RETURNING id`, other, target, jobID).Scan(&copyJobID); err != nil {
		t.Fatal(err)
	}
	backup := func(agent, job int64, kind, repo string) int64 {
		t.Helper()
		var id int64
		if err := e.pool.QueryRow(ctx, `INSERT INTO runs(agent_id, job_id, kind, status, trigger, repo_url, target_id, snapshot_id, started_at, finished_at)
			VALUES($1, $2, $3, 'success', 'manual', $4, $5, 'abcd1234', now(), now()) RETURNING id`, agent, job, kind, repo, target).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	files := backup(src, jobID, "backup", t.TempDir())
	cp := backup(other, copyJobID, "copy", t.TempDir())
	for _, c := range []struct {
		run, agent int64
		target     string
		want       bool
	}{
		{files, src, "", false},
		{files, src, "/tmp/r", false}, // the agent adds the folder itself
		{files, other, "", true},
		{files, other, "/tmp/r", true},
		{cp, src, "", false},
		{cp, other, "", true},
	} {
		rid, err := e.store.QueueRestore(ctx, c.run, c.agent, c.target, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		ar, err := e.srv.APIRun(ctx, rid)
		if err != nil {
			t.Fatal(err)
		}
		if ar.RestoreOtherAgent != c.want {
			t.Errorf("restore of run %d on agent %d into %q: other agent %v, want %v", c.run, c.agent, c.target, ar.RestoreOtherAgent, c.want)
		}
	}
}
