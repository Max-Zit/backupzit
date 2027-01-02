package server_test

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/server"
)

// After a restore over the original database the log backups made since do not
// continue the earlier full backup: they are neither offered nor sent along.
func TestLogChainEndsWithARestore(t *testing.T) {
	for _, engine := range []string{"", "mysql"} {
		t.Run("engine "+engine, func(t *testing.T) {
			x := newSourceEnv(t)
			name := "Microsoft Windows Server 2025"
			if engine != "" {
				name = "Debian GNU/Linux 12"
			}
			x.agent = x.enroll(t, "db1", name, "0.89.0")
			job := x.job(t, server.Job{Kind: server.JobSQL, Name: "db", Options: server.JobOptions{SQLEngine: engine}})
			t0 := time.Now().Add(-10 * time.Hour).Truncate(time.Hour)
			add := func(kind string, hour int, first, last string) int64 {
				at := t0.Add(time.Duration(hour) * time.Hour)
				db := repo.SQLDatabase{Name: "shop", FirstLSN: first, LastLSN: last, Start: at, Finish: at.Add(time.Minute)}
				if engine == "mysql" && kind == "log" {
					db.Name = "(binlog)"
				}
				d, _ := json.Marshal(map[string]any{"sql": repo.SQLBackup{Engine: engine, Kind: kind, Databases: []repo.SQLDatabase{db}}})
				var id int64
				if err := x.pool.QueryRow(x.ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, repo_url, target_id, status, snapshot_id, details, queued_at, started_at, finished_at)
					VALUES($1,$2,$3,'schedule','file:///r',$4,'success',$5,$6,$7,$7,$8) RETURNING id`, x.agent, job, map[string]string{"full": "sql-backup", "log": "sql-log"}[kind],
					x.target, repo.ID{byte(hour + 1)}.String(), d, at, at.Add(time.Minute)).Scan(&id); err != nil {
					t.Fatal(err)
				}
				return id
			}
			var full int64
			if engine == "mysql" {
				full = add("full", 0, "bin.000001:4", "bin.000001:4")
				add("log", 1, "bin.000001", "bin.000001")
				add("log", 5, "bin.000002", "bin.000002")
			} else {
				full = add("full", 0, "1", "10")
				add("log", 1, "10", "20")
				add("log", 5, "20", "30")
			}
			until := func() int {
				r, err := x.store.GetRun(x.ctx, full)
				if err != nil {
					t.Fatal(err)
				}
				p := x.store.SQLRestorePoints(x.ctx, r)
				if len(p) != 1 {
					t.Fatalf("points: %+v", p)
				}
				return int(p[0].LogUntil.Sub(t0).Hours())
			}
			restored := func(target string, hour int) {
				o, _ := json.Marshal(api.SQLRun{Engine: engine, Restore: &api.SQLRestore{Database: "shop", Target: target}})
				x.exec(t, `INSERT INTO runs(agent_id, kind, trigger, repo_url, status, vm_restore, queued_at, started_at, finished_at) VALUES($1,'sql-restore','manual','','success',$2,$3,$3,$3)`,
					x.agent, o, t0.Add(time.Duration(hour)*time.Hour))
			}
			restored("shop_copy", 2)
			if got := until(); got != 5 {
				t.Fatalf("after a restore as a copy: logs until hour %d, want 5", got)
			}
			restored("", 3)
			if got := until(); got != 1 {
				t.Errorf("after a restore over the original: logs until hour %d, want 1", got)
			}
			id, err := x.store.QueueSQLRestore(x.ctx, full, x.agent, "", api.SQLRestore{Database: "shop", LogSnapshots: []string{}})
			if err != nil {
				t.Fatal(err)
			}
			var raw []byte
			var run api.SQLRun
			_ = x.pool.QueryRow(x.ctx, `SELECT vm_restore FROM runs WHERE id=$1`, id).Scan(&raw)
			if json.Unmarshal(raw, &run) != nil || run.Restore == nil || len(run.Restore.LogSnapshots) != 1 {
				t.Errorf("log backups sent along: %s", raw)
			}
		})
	}
}

// The PostgreSQL of the console's computer holds the console itself: a restore
// operator does not get it by restoring it elsewhere.
func TestConsoleDatabaseRestoredByAdministratorsOnly(t *testing.T) {
	x := newSourceEnv(t)
	x.agent = x.enroll(t, "console1", "Debian GNU/Linux 12", "0.89.0")
	other := x.enroll(t, "db2", "Debian GNU/Linux 12", "0.89.0")
	defer server.UseConsoleHost("console1")()
	job := x.job(t, server.Job{Kind: server.JobSQL, Name: "db", Options: server.JobOptions{SQLEngine: "postgres"}})
	now := time.Now()
	d, _ := json.Marshal(map[string]any{"sql": repo.SQLBackup{Engine: "postgres", Kind: "full", Databases: []repo.SQLDatabase{
		{Name: "(cluster)", Start: now, Finish: now}, {Name: "backupzit", Start: now, Finish: now}}}})
	var full int64
	if err := x.pool.QueryRow(x.ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, repo_url, target_id, status, snapshot_id, details, started_at, finished_at)
		VALUES($1,$2,'sql-backup','schedule','file:///r',$3,'success',$4,$5,now(),now()) RETURNING id`, x.agent, job, x.target, repo.ID{9}.String(), d).Scan(&full); err != nil {
		t.Fatal(err)
	}
	if _, err := x.store.CreateUser(x.ctx, server.User{Username: "rest", Role: "restore"}, "rest-pass-1234"); err != nil {
		t.Fatal(err)
	}
	op := newClient(t, x.env)
	op.login("rest", "rest-pass-1234")
	restore := func(c *client, db string) string {
		_, loc, _ := c.do("POST", fmt.Sprintf("/runs/%d/restore", full), url.Values{"kind": {"sql"}, "database": {db}, "target_mode": {"new"}, "target": {"copy"}, "agent_id": {fmt.Sprint(other)}})
		return unflash(loc)
	}
	for _, db := range []string{"backupzit", "(cluster)"} {
		if m := restore(op, db); !strings.Contains(m, "only an administrator") {
			t.Errorf("%s by a restore operator: %s", db, m)
		}
	}
	if m := restore(x.admin, "backupzit"); !strings.Contains(m, "queued") {
		t.Errorf("by an administrator: %s", m)
	}
}
