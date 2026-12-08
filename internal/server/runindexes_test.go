package server_test

import (
	"strings"
	"testing"
)

// Migration 063: the queries over the whole run history use their indexes
// (a sequential scan of every run was the plan before).
func TestRunQueriesUseTheirIndexes(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	benchFleet(t, e, 25, 20, 100) // 50 000 runs
	if _, err := e.pool.Exec(ctx, `UPDATE runs SET kind='vm-backup', part='p' || (id % 3), missing_guests='["x"]' WHERE id % 10 = 0`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `ANALYZE runs`); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, index, sql string }{
		{"notifier", "runs_unnotified", `SELECT id, chat_notified FROM runs WHERE NOT notified AND finished_at IS NOT NULL ORDER BY chat_notified, finished_at LIMIT 100`},
		{"missing guests", "runs_vm_good", `SELECT DISTINCT ON (job_id, part) id, job_id, job_name, missing_guests, missing_ack FROM runs
			WHERE kind='vm-backup' AND status IN ('success','warning') AND job_id IS NOT NULL ORDER BY job_id, part, finished_at DESC`},
	} {
		rows, err := e.pool.Query(ctx, `EXPLAIN `+c.sql)
		if err != nil {
			t.Fatal(err)
		}
		var plan strings.Builder
		for rows.Next() {
			var l string
			if err := rows.Scan(&l); err != nil {
				t.Fatal(err)
			}
			plan.WriteString(l + "\n")
		}
		rows.Close()
		if !strings.Contains(plan.String(), c.index) {
			t.Errorf("%s does not use %s:\n%s", c.name, c.index, plan.String())
		}
	}
}
