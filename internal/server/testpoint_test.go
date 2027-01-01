package server_test

import (
	"testing"

	"github.com/max-zit/backupzit/internal/server"
)

// Restore tests read the newest full backup of databases, and the parts of a
// split backup in turn.
func TestRestoreTestPicksWhatToTest(t *testing.T) {
	x := newFixF(t)
	job := func(name string) int64 {
		id, err := x.store.CreateJob(x.ctx, server.Job{AgentID: x.agentID, TargetID: x.target, Name: name, Paths: []string{"/data"}, Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	add := func(job int64, kind, snapshot, part string, batch any, hoursAgo int) int64 {
		return x.id(t, `INSERT INTO runs(agent_id, job_id, kind, trigger, status, repo_url, target_id, snapshot_id, part, batch, queued_at, started_at, finished_at)
			SELECT $1,$2,$3,'manual','success','r',$4,$5,$6,$7::bigint,at,at,at FROM (SELECT now() - make_interval(hours => $8) AS at) q RETURNING id`,
			x.agentID, job, kind, x.target, snapshot, part, batch, hoursAgo)
	}
	test := func(job int64) (snapshot string) {
		t.Helper()
		id, err := x.store.QueueRestoreTest(x.ctx, job, "manual")
		if err != nil {
			t.Fatal(err)
		}
		if err := x.pool.QueryRow(x.ctx, `UPDATE runs SET status='success', finished_at=now() WHERE id=$1 RETURNING snapshot_id`, id).Scan(&snapshot); err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	sql := job("databases")
	add(sql, "sql-backup", "full1", "", nil, 30)
	add(sql, "sql-backup", "full2", "", nil, 10)
	add(sql, "sql-log", "log1", "", nil, 1)
	if got := test(sql); got != "full2" {
		t.Errorf("database job: tested %q", got)
	}

	vm := job("vcenter")
	old := add(vm, "vm-backup", "old", "proxy:1", nil, 50)
	x.exec(t, `UPDATE runs SET batch=id WHERE id=$1`, old)
	first := add(vm, "vm-backup", "a", "proxy:1", nil, 5)
	x.exec(t, `UPDATE runs SET batch=id WHERE id=$1`, first)
	add(vm, "vm-backup", "b", "proxy:2", first, 4)
	add(vm, "vm-backup", "c", "proxy:3", first, 3)
	var got []string
	for range 4 {
		got = append(got, test(vm))
	}
	if got[0] != "c" || got[1] != "b" || got[2] != "a" || got[3] != "c" {
		t.Errorf("parts tested in this order: %v", got)
	}
	// A new start goes on with the part that is next.
	second := add(vm, "vm-backup", "a2", "proxy:1", nil, 2)
	x.exec(t, `UPDATE runs SET batch=id WHERE id=$1`, second)
	add(vm, "vm-backup", "b2", "proxy:2", second, 1)
	add(vm, "vm-backup", "c2", "proxy:3", second, 0)
	if s := test(vm); s != "b2" {
		t.Errorf("after a new start: %q", s)
	}
}
