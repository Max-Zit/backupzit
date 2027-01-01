package server_test

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/server"
)

// maxQueryTime is far more than any of them needs (well below a second), also on
// a busy computer with the race detector; one that looks at the history again
// for every run of it takes minutes.
const maxQueryTime = 10 * time.Second

// What every scheduler pass and the dashboard read from the history of runs
// stays quick when it is long.
func TestSchedulerQueriesWithLongHistory(t *testing.T) {
	x := newFixF(t)
	const repos, runs = 20, 50000
	var first int64
	for i := range repos {
		id, err := x.store.CreateJob(x.ctx, server.Job{AgentID: x.agentID, TargetID: x.target, Name: fmt.Sprint("job", i), Paths: []string{"/data"}, Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = id
		}
	}
	// A year of backups, 3 % of them failed; now and then a data check and a
	// restore test, of which some were interrupted or cancelled.
	x.exec(t, `INSERT INTO runs(agent_id, job_id, kind, trigger, status, repo_url, target_id, snapshot_id, message, stats, queued_at, started_at, finished_at, cancel_by, cancel_at, cancel_reason)
		SELECT $1, $2::bigint+(n+n/100)%$3, kind, 'schedule', status, 'repo-'||((n+n/100)%$3), $4, CASE WHEN kind='backup' THEN md5(n::text) ELSE '' END,
			CASE WHEN status='failed' AND kind<>'backup' THEN 'agent stopped responding while the run was in progress' ELSE 'done' END, '{"files":10,"bytes_stored":1000}', at, at, at,
			CASE WHEN status='cancelled' THEN 'ann' END, CASE WHEN status='cancelled' THEN at END, CASE WHEN status='cancelled' THEN 'x' END
		FROM (SELECT n, CASE WHEN n%100=7 THEN 'repo-check' WHEN n%100=57 THEN 'verify' ELSE 'backup' END AS kind,
				CASE WHEN n%33=0 THEN 'failed' WHEN n%100 IN (7,57) AND n%700<100 THEN 'cancelled' WHEN n%100 IN (7,57) AND n%300<100 THEN 'failed' ELSE 'success' END AS status,
				now() - interval '1 year' * (1 - n::float/$5) AS at
			FROM generate_series(1,$5::int) n) q`, x.agentID, first, repos, x.target, runs)
	x.exec(t, `ANALYZE runs`)
	x.exec(t, `UPDATE agents SET last_seen_at=now()`)
	queries := x.srv.SchedulerQueries()
	names := make([]string, 0, len(queries))
	for name := range queries {
		names = append(names, name)
	}
	slices.Sort(names)
	now := time.Now()
	set := server.RestoreTestSettings{Enabled: true, Every: "weekly", Files: 1, MaxMB: 1, Blocks: 1, BootMinutes: 5, CheckEvery: "monthly"}
	for _, hours := range []bool{false, true} {
		set.CheckWindow, set.CheckDays, set.CheckFrom, set.CheckTo = hours, []int{0, 1, 2, 3, 4, 5, 6}, now.Hour(), (now.Hour()+1)%24
		if err := x.store.SetSetting(x.ctx, "restore_tests", set); err != nil {
			t.Fatal(err)
		}
		for pass := 1; pass <= 2; pass++ { // the second finds the checks the first queued
			for _, name := range names {
				begin := time.Now()
				if err := queries[name](x.ctx, now); err != nil {
					t.Errorf("%s: %v", name, err)
				}
				d := time.Since(begin)
				t.Logf("hours %v, pass %d, %-17s %6d ms", hours, pass, name, d.Milliseconds())
				if d > maxQueryTime {
					t.Errorf("%s takes %s with %d runs", name, d.Round(time.Millisecond), runs)
				}
			}
		}
		x.exec(t, `DELETE FROM runs WHERE status='queued'`)
	}
}
