package server_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/server"
)

// #212: a locked restore point is refused everywhere the console deletes, is
// named to the agents, and only somebody who may delete backups unlocks it.
func TestLockRestorePoint(t *testing.T) {
	e, a, _, target := localStartEnv(t)
	j := e.job(t, server.Job{AgentID: a, TargetID: target, Name: "docs", Schedule: `{"kind":"manual"}`, Retention: repo.RetentionPolicy{KeepLast: 1}})
	point := func() (int64, string) {
		t.Helper()
		run, err := e.store.QueueBackup(e.ctx, j, "manual")
		if err != nil {
			t.Fatal(err)
		}
		snap := fmt.Sprintf("%064x", run)
		e.end(t, a, run, api.RunResult{Status: api.StatusSuccess, SnapshotID: snap})
		return run, snap
	}
	run, snap := point()
	free, _ := point()
	// Storage the console may delete on itself (nothing answers there).
	if _, err := e.pool.Exec(e.ctx, `UPDATE storage_targets SET kind='sftp', url='sftp://u@127.0.0.1:1/x' WHERE id=$1`, target); err != nil {
		t.Fatal(err)
	}
	admin, op := newClient(t, e), newClient(t, e)
	admin.login("admin", "admin-pass-123")
	if _, err := e.store.CreateUser(e.ctx, server.User{Username: "op", Role: "operator"}, "operator-pass-1"); err != nil {
		t.Fatal(err)
	}
	op.login("op", "operator-pass-1")
	page := fmt.Sprintf("/runs/%d", run)
	lock := func(c *client, id int64, f url.Values) string {
		_, loc, _ := c.do("POST", fmt.Sprintf("/runs/%d/lock", id), f)
		return loc
	}
	if loc := lock(op, run, url.Values{}); !strings.Contains(loc, "err=") {
		t.Error("locked without a reason")
	}
	if loc := lock(op, run, url.Values{"reason": {"x"}, "until": {"2001-01-01"}}); !strings.Contains(loc, "err=") {
		t.Error("locked until the past")
	}
	if loc := lock(op, run, url.Values{"reason": {"legal case 12"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("lock: %s", loc)
	}
	if loc := lock(op, run, url.Values{"reason": {"again"}}); !strings.Contains(loc, "err=") {
		t.Error("locked twice")
	}
	if _, _, body := op.do("GET", page, nil); !strings.Contains(body, "legal case 12") || strings.Contains(body, "/unlock") {
		t.Error("the run page does not show the lock, or offers an operator to unlock")
	}

	// Named to an agent that is about to remove backups.
	next, err := e.store.QueueBackup(e.ctx, j, "manual")
	if err != nil {
		t.Fatal(err)
	}
	ar, err := e.srv.APIRun(e.ctx, next)
	if err != nil || strings.Join(ar.KeepSnapshots, " ") != snap || strings.Join(ar.LockedSnapshots, " ") != snap {
		t.Fatalf("run of the agent: %v keep %v locked %v", err, ar.KeepSnapshots, ar.LockedSnapshots)
	}
	if _, err := e.pool.Exec(e.ctx, `DELETE FROM runs WHERE id=$1`, next); err != nil {
		t.Fatal(err)
	}

	// Deleting in the console.
	del := func(id int64) string {
		_, loc, _ := admin.do("POST", fmt.Sprintf("/targets/%d/backups/delete", target), url.Values{"run": {fmt.Sprint(id)}, "reauth_password": {"admin-pass-123"}})
		return loc
	}
	if loc := del(run); !strings.Contains(loc, "locked+restore+point") {
		t.Errorf("deleting a locked restore point: %s", loc)
	}
	if loc := del(free); !strings.Contains(loc, "msg=") {
		t.Errorf("deleting another one: %s", loc)
	}
	e.srv.WaitCleanups()
	if err := e.store.DeleteJob(e.ctx, j); err != nil {
		t.Fatal(err)
	}
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/targets/%d/delete", target), url.Values{}); !strings.Contains(loc, "locked+restore+point") {
		t.Errorf("deleting the storage target: %s", loc)
	}
	if err := e.store.DeleteTarget(e.ctx, target); err == nil || !strings.Contains(err.Error(), "locked") {
		t.Errorf("deleting the storage target directly: %v", err)
	}

	// Unlocking: the right to delete, a confirmation, a second user.
	unlock := func(c *client, pw string) string {
		_, loc, _ := c.do("POST", page+"/unlock", url.Values{"reauth_password": {pw}})
		return loc
	}
	if code, _, _ := op.do("POST", page+"/unlock", url.Values{"reauth_password": {"operator-pass-1"}}); code != 403 {
		t.Errorf("an operator unlocks: %d", code)
	}
	if loc := unlock(admin, "wrong"); !strings.Contains(loc, "err=") {
		t.Error("unlocked without the password")
	}
	if err := e.store.SetSetting(e.ctx, "four_eyes", true); err != nil {
		t.Fatal(err)
	}
	if loc := unlock(admin, "admin-pass-123"); !strings.Contains(loc, "Waiting") {
		t.Errorf("four-eyes: %s", loc)
	}
	if n := e.count(t, `SELECT count(*) FROM snapshot_locks`); n != 1 {
		t.Fatal("unlocked without the second user")
	}
	if _, err := e.pool.Exec(e.ctx, `DELETE FROM approvals`); err != nil {
		t.Fatal(err)
	}
	if err := e.store.SetSetting(e.ctx, "four_eyes", false); err != nil {
		t.Fatal(err)
	}
	if loc := unlock(admin, "admin-pass-123"); !strings.Contains(loc, "msg=") {
		t.Errorf("unlock: %s", loc)
	}
	if loc := del(run); !strings.Contains(loc, "msg=") {
		t.Errorf("deleting after unlocking: %s", loc)
	}
	e.srv.WaitCleanups()
}

// A split backup is locked whole: not while some of its parts still run.
func TestLockSplitBackup(t *testing.T) {
	e, a, b, target := localStartEnv(t)
	add := func(agent int64, kind, status string, batch int64) int64 {
		t.Helper()
		var id int64
		if err := e.pool.QueryRow(e.ctx, `INSERT INTO runs(agent_id, kind, trigger, repo_url, target_id, status, batch) VALUES($1,$2,'schedule','r',$3,$4,NULLIF($5,0)) RETURNING id`,
			agent, kind, target, status, batch).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := e.pool.Exec(e.ctx, `UPDATE runs SET batch=COALESCE(batch, id), snapshot_id=CASE WHEN status='success' THEN lpad(id::text,64,'0') ELSE '' END WHERE id=$1`, id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	for _, kind := range []string{api.KindVMBackup, api.KindCopy} {
		for _, status := range []string{"queued", "running"} {
			first := add(a, kind, "success", 0)
			second := add(b, kind, status, first)
			third := add(a, kind, "success", first)
			lock := func() string {
				_, loc, _ := admin.do("POST", fmt.Sprintf("/runs/%d/lock", first), url.Values{"reason": {"audit"}})
				return loc
			}
			if loc := lock(); !strings.Contains(loc, "queued+or+running") {
				t.Errorf("%s, a part %s: %s", kind, status, loc)
			}
			if n := e.count(t, `SELECT count(*) FROM snapshot_locks WHERE run_id BETWEEN $1 AND $2`, first, third); n != 0 {
				t.Errorf("%s: %d parts locked", kind, n)
			}
			if _, err := e.pool.Exec(e.ctx, `UPDATE runs SET status='success', snapshot_id=lpad(id::text,64,'0') WHERE id=$1`, second); err != nil {
				t.Fatal(err)
			}
			if loc := lock(); !strings.Contains(loc, "msg=") {
				t.Errorf("%s, all finished: %s", kind, loc)
			}
			if n := e.count(t, `SELECT count(*) FROM snapshot_locks WHERE run_id BETWEEN $1 AND $2`, first, third); n != 3 {
				t.Errorf("%s: %d parts locked, want 3", kind, n)
			}
		}
	}
}

// A lock on a database log covers the full backup and the logs it needs; one
// that has ended goes; one whose restore point went shows on the dashboard.
func TestLockChainEndAndLoss(t *testing.T) {
	e, a, _, target := localStartEnv(t)
	var j int64 // not CreateJob: it asks for a Windows agent
	if err := e.pool.QueryRow(e.ctx, `INSERT INTO jobs(agent_id, target_id, name, kind, paths, excludes, schedule, enabled) VALUES($1,$2,'db','sql','{}','{}','',true) RETURNING id`, a, target).Scan(&j); err != nil {
		t.Fatal(err)
	}
	add := func(kind, status string) int64 {
		t.Helper()
		var id int64
		if err := e.pool.QueryRow(e.ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, repo_url, target_id, status, snapshot_id, started_at, finished_at)
			VALUES($1,$2,$3,'schedule','r',$4,$5,'',now(),now()) RETURNING id`, a, j, kind, target, status).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := e.pool.Exec(e.ctx, `UPDATE runs SET snapshot_id=lpad(id::text,64,'0') WHERE id=$1`, id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	add("sql-backup", "success")
	full := add("sql-backup", "success")
	add("sql-log", "success")
	log := add("sql-log", "success")
	add("sql-log", "success")
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	lock := func(until string) {
		t.Helper()
		if _, loc, _ := admin.do("POST", fmt.Sprintf("/runs/%d/lock", log), url.Values{"reason": {"audit"}, "until": {until}}); !strings.Contains(loc, "msg=") {
			t.Fatalf("lock: %s", loc)
		}
	}
	lock(time.Now().AddDate(0, 0, 3).Format("2006-01-02"))
	if n := e.count(t, `SELECT count(*) FROM snapshot_locks WHERE run_id BETWEEN $1 AND $2`, full, log); n != 3 || e.count(t, `SELECT count(*) FROM snapshot_locks`) != 3 {
		t.Errorf("%d snapshots of the chain locked, want 3", n)
	}
	if _, err := e.pool.Exec(e.ctx, `UPDATE snapshot_locks SET until=now()-interval '1 minute'`); err != nil {
		t.Fatal(err)
	}
	e.srv.LockPassForTest(e.ctx)
	if n := e.count(t, `SELECT count(*) FROM snapshot_locks`); n != 0 || e.count(t, `SELECT count(*) FROM audit_log WHERE action='backup.unlock'`) != 1 {
		t.Errorf("%d locks left after their end", n)
	}
	lock("")
	if _, err := e.pool.Exec(e.ctx, `UPDATE runs SET expired=true WHERE id=$1`, full); err != nil {
		t.Fatal(err)
	}
	e.srv.LockPassForTest(e.ctx)
	if _, _, body := admin.do("GET", "/", nil); !strings.Contains(body, "although it was locked") {
		t.Error("the dashboard does not tell that a locked restore point went")
	}
	// An agent's report does not end the lock, and what the console finds on
	// the storage itself counts more.
	if n := e.count(t, `SELECT count(*) FROM snapshot_locks`); n != 3 {
		t.Fatalf("%d locks", n)
	}
	ids := []string{fmt.Sprintf("%064d", full)}
	if keep, err := e.store.LockedForTest(e.ctx); err != nil || len(keep) != 3 {
		t.Errorf("a report ended the lock: %v %v", keep, err)
	}
	if err := e.store.NoteExtendedForTest(e.ctx, target, "r", ids, []string{}, ""); err != nil {
		t.Fatal(err)
	}
	e.srv.LockPassForTest(e.ctx)
	if n := e.count(t, `SELECT count(*) FROM snapshot_locks WHERE lost_at IS NOT NULL`); n != 0 || e.count(t, `SELECT count(*) FROM runs WHERE id=$1 AND expired`, full) != 0 {
		t.Error("found on the storage, but still shown as gone")
	}
}
