package server_test

import (
	"testing"
)

// The tray app's view of an agent: only its own jobs, by name, each with the
// last finished backup run and whether one is queued or running now. The
// query was rewritten for speed (one statement instead of one per job); this
// pins what it answers.
func TestAgentStatusSummarisesOwnJobs(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	ids := benchFleet(t, e, 2, 3, 0) // agents bench-0, bench-1 with job-1..job-3 each, no runs yet
	mine, other := ids[0], ids[1]

	jobs := map[string]int64{}
	rows, err := e.pool.Query(ctx, `SELECT name, id FROM jobs WHERE agent_id=$1`, mine)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var n string
		var id int64
		if err := rows.Scan(&n, &id); err != nil {
			t.Fatal(err)
		}
		jobs[n] = id
	}
	rows.Close()
	run := func(job int64, kind, status, msg string, agent int64, ago string) {
		t.Helper()
		if _, err := e.pool.Exec(ctx, `INSERT INTO runs(agent_id, job_id, kind, status, trigger, repo_url, queued_at, finished_at, message)
			VALUES($1,$2,$3,$4,'schedule','/r', now() - $6::interval, CASE WHEN $4 IN ('queued','running') THEN NULL ELSE now() - $6::interval END, $5)`,
			agent, job, kind, status, msg, ago); err != nil {
			t.Fatal(err)
		}
	}
	// job-1: a failed run, then a newer success, and one running now.
	run(jobs["job-1"], "backup", "failed", "old", mine, "3 days")
	run(jobs["job-1"], "backup", "success", "newest finished", mine, "1 day")
	run(jobs["job-1"], "backup", "running", "", mine, "1 minute")
	// job-2: only a restore, which is not a backup: no last status, not running.
	run(jobs["job-2"], "restore", "success", "restored", mine, "2 days")
	run(jobs["job-2"], "restore", "running", "", mine, "1 minute")
	// job-3 is switched off and has no runs.
	if _, err := e.pool.Exec(ctx, `UPDATE jobs SET enabled=false WHERE id=$1`, jobs["job-3"]); err != nil {
		t.Fatal(err)
	}
	// The other agent's job must not show up.
	var otherJob int64
	if err := e.pool.QueryRow(ctx, `SELECT id FROM jobs WHERE agent_id=$1 LIMIT 1`, other).Scan(&otherJob); err != nil {
		t.Fatal(err)
	}
	run(otherJob, "backup", "success", "not mine", other, "1 hour")

	st, err := e.srv.AgentStatusForTest(ctx, mine)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Jobs) != 3 {
		t.Fatalf("jobs: %+v", st.Jobs)
	}
	for i, n := range []string{"job-1", "job-2", "job-3"} {
		if st.Jobs[i].Name != n {
			t.Fatalf("order: job %d is %s, want %s", i, st.Jobs[i].Name, n)
		}
	}
	j1, j2, j3 := st.Jobs[0], st.Jobs[1], st.Jobs[2]
	if j1.LastStatus != "success" || j1.LastMessage != "newest finished" || j1.LastFinished == nil || !j1.Running || !j1.Enabled || j1.NextRun != nil && j1.Schedule == "" {
		t.Errorf("job-1: %+v", j1)
	}
	if j2.LastStatus != "" || j2.LastFinished != nil || j2.Running {
		t.Errorf("job-2 (restores only): %+v", j2)
	}
	if j3.Enabled || j3.NextRun != nil || j3.Running || j3.LastStatus != "" {
		t.Errorf("job-3 (off, no runs): %+v", j3)
	}
	// An agent without jobs gets an empty list, not null.
	if empty, err := e.srv.AgentStatusForTest(ctx, 999999); err != nil || empty.Jobs == nil || len(empty.Jobs) != 0 {
		t.Errorf("agent without jobs: %+v %v", empty, err)
	}
}
