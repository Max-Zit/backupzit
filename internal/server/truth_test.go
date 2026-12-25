package server_test

import (
	"fmt"
	"html"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// 0.82: what looks like a good backup must be one.
func TestCoverageTellsTheTruth(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	target, _ := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	off, _ := e.store.CreateTarget(ctx, server.Target{Name: "off", Kind: "local", URL: t.TempDir()})
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test"); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	a := agents[0]
	if err := e.store.TouchAgent(ctx, a.ID, api.PollRequest{Hostname: "srv", OS: "Windows Server 2022"}, ""); err != nil {
		t.Fatal(err)
	}
	mk := func(j server.Job) int64 {
		t.Helper()
		j.AgentID, j.Enabled = a.ID, true
		if j.TargetID == 0 {
			j.TargetID = target
		}
		id, err := e.store.CreateJob(ctx, j)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.pool.Exec(ctx, `UPDATE jobs SET created_at=now()-interval '90 days' WHERE id=$1`, id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	run := func(job int64, kind, status, snapshot string, hoursAgo float64) {
		t.Helper()
		if _, err := e.pool.Exec(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, repo_url, target_id, status, snapshot_id, queued_at, started_at, finished_at)
			SELECT $1,$2,$3,'schedule','r',$4,$5,$6,x,x,x FROM (SELECT now()-make_interval(secs => $7) AS x) y`, a.ID, job, kind, target, status, snapshot, hoursAgo*3600); err != nil {
			t.Fatal(err)
		}
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	attention := func() string { _, _, b := admin.do("GET", "/", nil); return html.UnescapeString(b) }

	// A failed full backup is not hidden by the log backup after it.
	sql := mk(server.Job{Kind: server.JobSQL, Name: "erp-db", Paths: []string{"erp"}, Schedule: "0 22 * * *"})
	run(sql, "sql-backup", "success", "aa", 30)
	run(sql, "sql-backup", "failed", "", 6)
	run(sql, "sql-log", "success", "ab", 1)
	jobs, _ := e.store.ListJobs(ctx)
	for _, j := range jobs {
		if j.ID == sql && (j.LastStatus == nil || *j.LastStatus != "failed") {
			t.Errorf("status of the database job: %v, want failed", j.LastStatus)
		}
	}
	if !strings.Contains(attention(), "the last run failed") {
		t.Error("the dashboard does not say that the full backup failed")
	}

	// A copy is as old as what it copied; an empty log run is no backup.
	src := mk(server.Job{Kind: server.JobFiles, Name: "files", Paths: []string{`C:\Data`}})
	cp := mk(server.Job{Kind: server.JobCopy, Name: "offsite", TargetID: off, SourceJobID: &src})
	logs := mk(server.Job{Kind: server.JobSQL, Name: "simple-db", Paths: []string{"x"}})
	run(src, "backup", "success", "ba", 24*20)
	run(src, "backup", "failed", "", 3)
	run(cp, "copy", "success", "ba", 24*20-1)
	run(cp, "copy", "success", "", 1)
	run(logs, "sql-backup", "success", "ca", 24*20)
	run(logs, "sql-log", "success", "", 1)
	if _, err := e.pool.Exec(ctx, `UPDATE jobs SET options = options || '{"rpo_hours":48}' WHERE id = ANY($1)`, []int64{cp, logs}); err != nil {
		t.Fatal(err)
	}
	body := attention()
	if n := strings.Count(body, "RPO missed:"); n != 2 {
		t.Errorf("%d jobs outside their RPO on the dashboard, want the copy and the database", n)
	}
	// The source is fine again, but nothing was copied since.
	run(src, "backup", "success", "bc", 0.5)
	if n := strings.Count(attention(), "RPO missed:"); n != 2 {
		t.Errorf("%d missed RPOs before the new backup is copied, want 2", n)
	}
	run(src, "backup", "success", "bb", 2)
	run(cp, "copy", "success", "bb", 1)
	run(logs, "sql-log", "success", "cb", 1)
	if strings.Contains(attention(), "RPO missed:") {
		t.Error("new data, and the RPO is still missed")
	}

	// PostgreSQL without a change since the last log backup: nothing to store,
	// and the backup is as good as new.
	idle := mk(server.Job{Kind: server.JobSQL, Name: "idle-db", Paths: []string{"y"}})
	if _, err := e.pool.Exec(ctx, `UPDATE jobs SET options = options || '{"rpo_hours":48,"sql_engine":"postgres"}' WHERE id=$1`, idle); err != nil {
		t.Fatal(err)
	}
	run(idle, "sql-backup", "success", "ea", 24*20)
	run(idle, "sql-log", "success", "", 1)
	if strings.Contains(attention(), "RPO missed:") {
		t.Error("an idle PostgreSQL server misses its RPO")
	}

	// A clock that was years ahead for a moment: the schedule goes on, and a
	// "success" from the future does not count.
	fut := mk(server.Job{Kind: server.JobFiles, Name: "future", Paths: []string{`C:\Data`}, Schedule: "0 * * * *"})
	if _, err := e.pool.Exec(ctx, `UPDATE jobs SET last_scheduled_at=now()+interval '4 years', options = options || '{"rpo_hours":48}' WHERE id=$1`, fut); err != nil {
		t.Fatal(err)
	}
	run(fut, "backup", "success", "da", -24*365*4)
	if !strings.Contains(attention(), "RPO missed:") {
		t.Error("a backup from the future meets the RPO")
	}
	sched := server.NewScheduler(e.store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	now := time.Now()
	sched.Tick(ctx, now)
	sched.Tick(ctx, now.Add(61*time.Minute))
	var n int
	_ = e.pool.QueryRow(ctx, `SELECT count(*) FROM runs WHERE job_id=$1 AND kind='backup' AND trigger='schedule' AND status='queued'`, fut).Scan(&n)
	if n != 1 {
		t.Errorf("%d runs queued after the clock was set back, want 1", n)
	}
}

// A job that follows another one and cannot start says so once.
func TestFollowerThatNeverStartsIsNoted(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	target, _ := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	off, _ := e.store.CreateTarget(ctx, server.Target{Name: "off", Kind: "local", URL: t.TempDir()})
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test"); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	src, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobFiles, Name: "files", AgentID: agents[0].ID, TargetID: target, Paths: []string{`C:\Data`}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	cp, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobCopy, Name: "offsite", AgentID: agents[0].ID, TargetID: off, SourceJobID: &src, Enabled: true, Schedule: `{"kind":"after"}`})
	if err != nil {
		t.Fatal(err)
	}
	noted := func() bool {
		var b []byte
		_ = e.pool.QueryRow(ctx, `SELECT value::text FROM settings WHERE key='schedule_misses'`).Scan(&b)
		return strings.Contains(string(b), fmt.Sprintf(`"%d"`, cp))
	}
	for range 2 {
		if _, err := e.store.QueueCopiesAfter(ctx, src); err != nil {
			t.Fatal(err)
		}
	}
	if noted() {
		t.Error("a copy that only waits a moment is reported")
	}
	if _, err := e.pool.Exec(ctx, `UPDATE runs SET queued_at=now()-interval '13 hours' WHERE job_id=$1`, cp); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.QueueCopiesAfter(ctx, src); err != nil {
		t.Fatal(err)
	}
	if !noted() {
		t.Error("a copy waiting for an agent that is off for good is not reported")
	}
}
