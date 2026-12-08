package server_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/max-zit/backupzit/internal/server"
)

// benchFleet fills the console with agents, jobs and a run history of the
// size a larger site has: agents × jobsPer jobs, each with runsPer finished
// runs. It returns the ids of the agents.
func benchFleet(tb testing.TB, e *env, agents, jobsPer, runsPer int) []int64 {
	tb.Helper()
	ctx := e.ctx
	target, err := e.store.CreateTarget(ctx, server.Target{Name: "bench", Kind: "local", URL: tb.TempDir()})
	if err != nil {
		tb.Fatal(err)
	}
	var ids []int64
	for i := 0; i < agents; i++ {
		var id int64
		err := e.pool.QueryRow(ctx, `INSERT INTO agents(uuid, secret_hash, hostname, repo_dir, os, arch, version, last_seen_at)
			VALUES($1, 'x', $2, $3, 'linux', 'amd64', '1', now()) RETURNING id`,
			fmt.Sprintf("bench-%d", i), fmt.Sprintf("host-%03d", i), fmt.Sprintf("host-%03d", i)).Scan(&id)
		if err != nil {
			tb.Fatal(err)
		}
		ids = append(ids, id)
	}
	if _, err := e.pool.Exec(ctx, `INSERT INTO jobs(agent_id, target_id, name, paths, schedule, enabled, kind)
		SELECT a.id, $1, 'job-' || g, ARRAY['/data'], '', true, 'files'
		FROM agents a, generate_series(1, $2) g WHERE a.uuid LIKE 'bench-%'`, target, jobsPer); err != nil {
		tb.Fatal(err)
	}
	// Finished runs, spread over the last 90 days; a few percent not yet
	// reported by mail, as after an outage of the mail server.
	if _, err := e.pool.Exec(ctx, `INSERT INTO runs(agent_id, job_id, kind, status, trigger, repo_url, target_id, queued_at, started_at, finished_at, notified, message)
		SELECT j.agent_id, j.id, 'backup', CASE WHEN r % 17 = 0 THEN 'failed' ELSE 'success' END, 'schedule', '/repo', $1,
			now() - make_interval(mins => (r * 97 + j.id::int % 13) % 129600),
			now() - make_interval(mins => (r * 97 + j.id::int % 13) % 129600),
			now() - make_interval(mins => (r * 97 + j.id::int % 13) % 129600) + interval '5 minutes',
			r % 50 <> 0, 'ok'
		FROM jobs j, generate_series(1, $2) r`, target, runsPer); err != nil {
		tb.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `ANALYZE`); err != nil {
		tb.Fatal(err)
	}
	return ids
}

// Tray status of one agent among 25 with 500 jobs and 25 000 runs.
func BenchmarkAgentStatus(b *testing.B) {
	e := setup(b)
	ids := benchFleet(b, e, 25, 20, 50)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		st, err := e.srv.AgentStatusForTest(context.Background(), ids[i%len(ids)])
		if err != nil || len(st.Jobs) != 20 {
			b.Fatalf("%v %v", st, err)
		}
	}
}

// The overview page reads the newest successful run of every job from a
// history of 100 000 runs.
func BenchmarkCoverageLast(b *testing.B) {
	e := setup(b)
	benchFleet(b, e, 25, 20, 200)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if n, err := e.store.CoverageLastForTest(context.Background()); err != nil || n != 500 {
			b.Fatalf("%d %v", n, err)
		}
	}
}

// The notifier looks for finished runs nobody was told about, every minute.
func BenchmarkPendingAlerts(b *testing.B) {
	e := setup(b)
	benchFleet(b, e, 25, 20, 200)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rows, err := e.pool.Query(context.Background(), `SELECT id, chat_notified FROM runs WHERE NOT notified AND finished_at IS NOT NULL
			ORDER BY chat_notified, finished_at LIMIT 100`)
		if err != nil {
			b.Fatal(err)
		}
		n := 0
		for rows.Next() {
			n++
		}
		rows.Close()
		if n != 100 {
			b.Fatalf("%d", n)
		}
	}
}
