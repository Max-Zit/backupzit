package server_test

import (
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// With hours for the data checks, a computer that is always busy then does not
// keep the others of its storage from being checked, and the dashboard names
// what was not checked for long.
func TestDataChecksTakeTurnsAndOverdue(t *testing.T) {
	x := newFixF(t)
	var jobs []int64
	for _, name := range []string{"busy-pc", "other-pc"} {
		id, err := x.store.CreateJob(x.ctx, server.Job{AgentID: x.agentID, TargetID: x.target, Name: name, Paths: []string{"/data"}, Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		jobs = append(jobs, id)
		x.exec(t, `INSERT INTO runs(agent_id, job_id, kind, trigger, status, repo_url, target_id, snapshot_id, queued_at, started_at, finished_at)
			SELECT $1,$2,'backup','manual','success',$4,$3,'aa',at,at,at FROM (SELECT now() - interval '90 days' AS at) q`, x.agentID, id, x.target, name)
	}
	// The busy one was checked longer ago.
	for i, days := range []int{80, 70} {
		x.exec(t, `INSERT INTO runs(agent_id, job_id, kind, trigger, status, repo_url, target_id, queued_at, started_at, finished_at)
			SELECT $1,$2,'repo-check','schedule','success',$4,$3,at,at,at FROM (SELECT now() - make_interval(days => $5) AS at) q`, x.agentID, jobs[i], x.target, []string{"busy-pc", "other-pc"}[i], days)
	}
	now := time.Now()
	set := server.RestoreTestSettings{Every: "weekly", Files: 1, MaxMB: 1, Blocks: 1, BootMinutes: 5, CheckEvery: "monthly",
		CheckWindow: true, CheckDays: []int{0, 1, 2, 3, 4, 5, 6}, CheckFrom: now.Hour(), CheckTo: (now.Hour() + 1) % 24}
	save := func() {
		if err := x.store.SetSetting(x.ctx, "restore_tests", set); err != nil {
			t.Fatal(err)
		}
	}
	save()
	sched := server.NewScheduler(x.store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	tick := func(at time.Time) {
		x.exec(t, `UPDATE agents SET last_seen_at=now()`)
		sched.Tick(x.ctx, at)
	}
	waiting := func() int64 {
		return x.id(t, `SELECT COALESCE(sum(job_id), 0)::bigint FROM runs WHERE kind='repo-check' AND status='queued'`)
	}
	if tick(now); waiting() != jobs[0] {
		t.Fatalf("first: job %d, want the one checked longest ago", waiting())
	}
	if tick(now.Add(3 * time.Hour)); waiting() != 0 {
		t.Fatal("still queued after the hours")
	}
	if tick(now); waiting() != jobs[1] {
		t.Errorf("then: job %d, want the other one", waiting())
	}

	admin := newClient(t, x.env)
	admin.login("admin", "admin-pass-123")
	overdue := func() int {
		_, _, page := admin.do("GET", "/", nil)
		return strings.Count(page, "data check overdue")
	}
	if n := overdue(); n != 2 {
		t.Errorf("%d overdue checks on the dashboard, want 2", n)
	}
	x.exec(t, `UPDATE runs SET status='failed', message=$2, finished_at=now() WHERE kind='repo-check' AND job_id=$1`, jobs[0], api.AgentStoppedMessage)
	x.exec(t, `UPDATE runs SET status='success', finished_at=now() WHERE kind='repo-check' AND job_id=$1`, jobs[1])
	if n := overdue(); n != 1 {
		t.Errorf("%d overdue, want the one whose checks were interrupted", n)
	}
	set.CheckSince = now // turned on just now
	if save(); overdue() != 0 {
		t.Error("overdue right after the checks were turned on")
	}
}
