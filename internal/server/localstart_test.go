package server_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/server"
)

// localStartEnv is a console with two computers and a storage target.
func localStartEnv(t *testing.T) (e *env, a, b, target int64) {
	e = setup(t)
	for _, n := range []string{"a", "b"} {
		token, _, _ := e.store.CreateEnrollmentToken(e.ctx, time.Hour)
		if _, err := agent.Enroll(e.ctx, e.ts.URL, token, e.fp, "0.83.0"); err != nil {
			t.Fatal(n, err)
		}
	}
	agents, _ := e.store.ListAgents(e.ctx)
	target, err := e.store.CreateTarget(e.ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	if err != nil || len(agents) != 2 {
		t.Fatal(err, len(agents))
	}
	return e, agents[0].ID, agents[1].ID, target
}

func (e *env) job(t *testing.T, j server.Job) int64 {
	t.Helper()
	j.Enabled = true
	if j.Kind != "copy" {
		j.Paths = []string{"/srv"}
	}
	id, err := e.store.CreateJob(e.ctx, j)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (e *env) end(t *testing.T, agentID, run int64, res api.RunResult) {
	t.Helper()
	if _, err := e.pool.Exec(e.ctx, `UPDATE runs SET status='running', started_at=now() WHERE id=$1`, run); err != nil {
		t.Fatal(err)
	}
	if err := e.store.FinishRun(e.ctx, agentID, run, res); err != nil {
		t.Fatal(err)
	}
}

// A computer that reports each of its own starts as failed is stopped too, and
// its records do not push out those of the good backups.
func TestLocalStartsThatFailAreLimited(t *testing.T) {
	e, a, _, target := localStartEnv(t)
	j := e.job(t, server.Job{AgentID: a, TargetID: target, Name: "docs", Schedule: `{"kind":"daily","times":["22:00"]}`, Retention: repo.RetentionPolicy{KeepLast: 7}})
	n := 0
	for ; n < 40; n++ {
		run, err := e.store.QueueBackup(e.ctx, j, "agent")
		if err != nil {
			if !strings.Contains(err.Error(), "within a day") {
				t.Fatal(err)
			}
			break
		}
		e.end(t, a, run, api.RunResult{Status: api.StatusFailed, SnapshotID: fmt.Sprintf("%064x", n+1)})
	}
	if n != 20 {
		t.Errorf("%d failed starts accepted, want 20", n)
	}
	if _, err := e.store.QueueBackup(e.ctx, j, "manual"); err != nil {
		t.Errorf("the console is limited too: %v", err)
	}
	// One good backup long ago, thousands of planted records since.
	if _, err := e.pool.Exec(e.ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, repo_url, target_id, status, snapshot_id, started_at, finished_at)
		SELECT $1,$2,'backup',CASE WHEN g=1 THEN 'schedule' ELSE 'agent' END,'x',$3,'failed',lpad(to_hex(g+1000),64,'0'),now(),now() FROM generate_series(1,11000) g`, a, j, target); err != nil {
		t.Fatal(err)
	}
	list, err := e.store.JobOriginsForTest(e.ctx, j)
	if err != nil {
		t.Fatal(err)
	}
	good, local := 0, 0
	for i, o := range list {
		if i > 0 && o.ID == list[i-1].ID {
			t.Fatal("an origin twice")
		}
		if o.Local {
			local++
		} else {
			good++
		}
	}
	if good != 1 || local != 1000 {
		t.Errorf("%d good and %d local origins, want 1 and 1000", good, local)
	}
}

// A click on one computer does not start another computer's job each time,
// also not by way of a copy job.
func TestLocalStartOverACopyJob(t *testing.T) {
	e, a, b, target := localStartEnv(t)
	second, _ := e.store.CreateTarget(e.ctx, server.Target{Name: "offsite", Kind: "local", URL: t.TempDir()})
	src := e.job(t, server.Job{AgentID: a, TargetID: target, Name: "docs", Schedule: `{"kind":"manual"}`})
	cp := e.job(t, server.Job{AgentID: a, TargetID: second, Name: "copy", Kind: "copy", SourceJobID: &src, Schedule: server.Schedule{Kind: server.SchedAfter}.Encode()})
	other := e.job(t, server.Job{AgentID: b, TargetID: target, Name: "other", Schedule: server.Schedule{Kind: server.SchedChain, AfterJob: cp}.Encode()})
	started := func() int { return e.count(t, `SELECT count(*) FROM runs WHERE job_id=$1`, other) }
	round := func(trigger string) {
		t.Helper()
		run, err := e.store.QueueBackup(e.ctx, src, trigger)
		if err != nil {
			t.Fatal(err)
		}
		e.end(t, a, run, api.RunResult{Status: api.StatusSuccess, SnapshotID: fmt.Sprintf("%064x", run)})
		ids, err := e.store.QueueCopiesAfterRunForTest(e.ctx, src, run)
		if err != nil || len(ids) != 1 {
			t.Fatalf("copy: %v %v", ids, err)
		}
		e.end(t, a, ids[0], api.RunResult{Status: api.StatusSuccess, SnapshotID: fmt.Sprintf("%064x", run)})
		next, err := e.store.ChainAfterRunForTest(e.ctx, ids[0])
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range next {
			e.end(t, b, id, api.RunResult{Status: api.StatusSuccess, SnapshotID: fmt.Sprintf("%064x", id)})
		}
	}
	for range 4 {
		round("agent")
	}
	if n := started(); n != 1 {
		t.Errorf("four clicks started the other computer's job %d times, want 1", n)
	}
	round("schedule")
	if n := started(); n != 2 {
		t.Errorf("after a scheduled backup: %d starts, want 2", n)
	}
}

// What an agent says it removed counts only for runs that remove backups, and
// oversized details are not kept.
func TestFinishedRunIsNotBelievedBlindly(t *testing.T) {
	e, a, b, target := localStartEnv(t)
	j := e.job(t, server.Job{AgentID: a, TargetID: target, Name: "docs", Schedule: `{"kind":"manual"}`})
	run, err := e.store.QueueBackup(e.ctx, j, "manual")
	if err != nil {
		t.Fatal(err)
	}
	snap := strings.Repeat("ab", 32)
	big, _ := json.Marshal(map[string]string{"x": strings.Repeat("y", 2<<20)})
	e.end(t, a, run, api.RunResult{Status: api.StatusSuccess, SnapshotID: snap, Details: big})
	if n := e.count(t, `SELECT count(*) FROM runs WHERE id=$1 AND details IS NULL AND array_to_string(errors,' ') LIKE '%not kept%'`, run); n != 1 {
		t.Error("2 MiB of details of a file backup are kept")
	}
	restore, err := e.store.QueueRestore(e.ctx, run, b, "/tmp/x", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	e.end(t, b, restore, api.RunResult{Status: api.StatusSuccess, Forgotten: []string{snap}})
	if n := e.count(t, `SELECT count(*) FROM runs WHERE id=$1 AND NOT expired`, run); n != 1 {
		t.Error("a restore on another computer hid the backup")
	}
}
