package server_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/server"
)

// A restore to a point in time reaches as far as the log backups do, however
// much they report, and the restore wizard leaves no backup out in silence.
func TestLargeDetailsLoseNoRestorePoint(t *testing.T) {
	x := newFixF(t)
	defer server.SetListLimits(1<<20, 10<<20)()
	job, err := x.store.CreateJob(x.ctx, server.Job{AgentID: x.agentID, TargetID: x.target, Name: "databases", Paths: []string{"/data"}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	x.exec(t, `UPDATE jobs SET kind='sql' WHERE id=$1`, job)
	const databases, logs = 400, 24
	// Each run names every database: about 100 KB, 2.5 MB together.
	details := func(kind string, first, last, hour int) string {
		var dbs []string
		for i := range databases {
			dbs = append(dbs, fmt.Sprintf(`{"name":"db%03d","file":"/%s/db%03d-%s.bak","size":10,"first_lsn":"%d","last_lsn":"%d","start":"2027-01-01T%02d:00:00Z","finish":"2027-01-01T%02d:30:00Z"}`,
				i, kind, i, strings.Repeat("f", 100), first, last, hour, hour))
		}
		return `{"sql":{"instance":"","kind":"` + kind + `","databases":[` + strings.Join(dbs, ",") + `]}}`
	}
	add := func(kind, snapshot, details string) int64 {
		return x.id(t, `INSERT INTO runs(agent_id, job_id, kind, trigger, status, repo_url, target_id, snapshot_id, queued_at, started_at, finished_at, details, stats)
			VALUES($1,$2,$3,'manual','success','r',$4,$5,now(),now(),now(),$6,'{"bytes_read":7}') RETURNING id`, x.agentID, job, kind, x.target, snapshot, details)
	}
	full := add("sql-backup", "full", details("full", 1, 10, 0))
	for i := 1; i < logs; i++ {
		add("sql-log", fmt.Sprint("log", i), details("log", 10*i, 10*i+10, i))
	}
	run, err := x.store.GetRun(x.ctx, full)
	if err != nil {
		t.Fatal(err)
	}
	points := x.store.SQLRestorePoints(x.ctx, run)
	if len(points) != databases {
		t.Fatalf("%d databases", len(points))
	}
	for _, p := range points {
		if p.LogUntil.UTC().Hour() != logs-1 {
			t.Fatalf("%s: logs until %s, want the last one", p.Name, p.LogUntil.UTC())
		}
	}

	// Ten VM backups of about 300 KB each in the wizard: a page ends where there
	// is no more room, and the next one goes on there.
	vms := make([]string, 5000)
	for i := range vms {
		vms[i] = fmt.Sprintf(`{"vmid":%d,"type":"qemu","name":"vm%d","platform":"proxmox","size":1,"consistency":%q}`, 100+i, i, strings.Repeat("c", 50))
	}
	for i := range 10 {
		x.exec(t, `UPDATE runs SET kind='vm-backup' WHERE id=$1`, add("vm-backup", fmt.Sprint("vm", i), `{"guests":[`+strings.Join(vms, ",")+`]}`))
	}
	seen, pages, before := map[int64]bool{}, 0, int64(0)
	for {
		runs, more, err := x.store.ListRestorePoints(x.ctx, before)
		if err != nil || len(runs) == 0 {
			t.Fatal(len(runs), err)
		}
		pages++
		for _, r := range runs {
			if seen[r.ID] || len(r.Details) == 0 || strings.Contains(string(r.Details), "cccc") {
				t.Errorf("run %d: twice, or not what the wizard needs (%d bytes)", r.ID, len(r.Details))
			}
			seen[r.ID] = true
			before = r.ID
		}
		if !more {
			break
		}
	}
	if len(seen) != 11 || pages < 2 {
		t.Errorf("%d restore points on %d pages, want 11", len(seen), pages)
	}
	// The form of the chosen one has the whole run.
	admin := newClient(t, x.env)
	admin.login("admin", "admin-pass-123")
	_, _, page := admin.do("GET", "/restore?type=vm", nil)
	if !strings.Contains(page, "/restore?before=") || strings.Contains(page, "newest 5000 restore points") {
		t.Error("the page does not link to the older ones, or names a wrong number")
	}
	_, _, page = admin.do("GET", fmt.Sprintf("/restore?type=sql&src=sql:mssql:%s::db001&run=%d&before=%d", run.Hostname, full, before+1), nil)
	if !strings.Contains(page, `name="stop_at"`) {
		t.Error("the form of a database offers no point in time")
	}
}
