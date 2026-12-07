package server_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/server"
)

// 0.71 S15: one chained job or copy job that cannot be queued does not keep
// the others from running (the chain is decided only once); each error is
// reported.
func TestChainAndCopiesContinueAfterAnError(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "0.70.0"); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	aid := agents[0].ID
	target, _ := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	offsite, _ := e.store.CreateTarget(ctx, server.Target{Name: "offsite", Kind: "local", URL: t.TempDir()})
	job := func(name string, kind string, src *int64, sc server.Schedule) int64 {
		tid := target
		if kind == server.JobCopy {
			tid = offsite // a copy goes to other storage
		}
		id, err := e.store.CreateJob(ctx, server.Job{AgentID: aid, TargetID: tid, Name: name, Kind: kind, SourceJobID: src,
			Paths: []string{"/srv"}, Enabled: true, Schedule: sc.Encode()})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	// broken makes a job impossible to queue (its stored options cannot be
	// read).
	broken := func(id int64) {
		if _, err := e.pool.Exec(ctx, `UPDATE jobs SET options='[]'::jsonb WHERE id=$1`, id); err != nil {
			t.Fatal(err)
		}
	}
	queued := func(id int64, trigger string) int {
		var n int
		e.pool.QueryRow(ctx, `SELECT count(*) FROM runs WHERE job_id=$1 AND trigger=$2`, id, trigger).Scan(&n)
		return n
	}

	db := job("database", "", nil, server.Schedule{Kind: server.SchedManual})
	bad := job("bad", "", nil, server.Schedule{Kind: server.SchedChain, AfterJob: db, AfterAny: true})
	good := job("good", "", nil, server.Schedule{Kind: server.SchedChain, AfterJob: db, AfterAny: true})
	badCopy := job("bad copy", server.JobCopy, &db, server.Schedule{Kind: server.SchedAfter})
	goodCopy := job("good copy", server.JobCopy, &db, server.Schedule{Kind: server.SchedAfter})
	broken(bad)
	broken(badCopy)

	ids, err := e.store.QueueChainAfter(ctx, db, true)
	if len(ids) != 1 || queued(good, "after-job") != 1 {
		t.Fatalf("chain: queued %v, good job %d runs", ids, queued(good, "after-job"))
	}
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("chained job %d", bad)) {
		t.Fatalf("chain error not reported: %v", err)
	}

	ids, err = e.store.QueueCopiesAfter(ctx, db)
	if len(ids) != 1 || queued(goodCopy, "after-backup") != 1 {
		t.Fatalf("copies: queued %v, good copy %d runs", ids, queued(goodCopy, "after-backup"))
	}
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("copy job %d", badCopy)) {
		t.Fatalf("copy error not reported: %v", err)
	}
}
