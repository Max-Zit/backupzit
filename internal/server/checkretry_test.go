package server_test

import (
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// A data check or a restore test that ended with its agent is repeated a day
// later, a few times in an interval.
func TestInterruptedChecksAreRepeated(t *testing.T) {
	x := newFixF(t)
	job, err := x.store.CreateJob(x.ctx, server.Job{AgentID: x.agentID, TargetID: x.target, Name: "files", Paths: []string{"/data"}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	x.exec(t, `INSERT INTO runs(agent_id, job_id, kind, trigger, status, repo_url, target_id, snapshot_id, queued_at, started_at, finished_at)
		SELECT $1,$2,'backup','manual','success','r',$3,'aa',at,at,at FROM (SELECT now() - interval '40 days' AS at) q`, x.agentID, job, x.target)
	sched := server.NewScheduler(x.store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	tick := func() {
		x.exec(t, `UPDATE agents SET last_seen_at=now()`)
		sched.Tick(x.ctx, time.Now())
	}
	queued := func(kind string) int64 {
		return x.id(t, `SELECT count(*) FROM runs WHERE kind=$1 AND status='queued'`, kind)
	}
	end := func(kind, message string, stale bool) {
		x.exec(t, `UPDATE runs SET status='failed', message=$2, stale_failed=$3, started_at=queued_at, finished_at=now() WHERE kind=$1 AND status='queued'`, kind, message, stale)
	}
	later := func(kind string) {
		x.exec(t, `UPDATE runs SET queued_at=queued_at - interval '25 hours', started_at=started_at - interval '25 hours', finished_at=finished_at - interval '25 hours' WHERE kind=$1`, kind)
	}
	for _, kind := range []string{api.KindRepoCheck, api.KindVerify} {
		tick()
		for try, message := range []string{api.AgentStoppedMessage, server.OrphanMessage, "gone"} {
			if n := queued(kind); n != 1 {
				t.Fatalf("%s, try %d: %d queued", kind, try+1, n)
			}
			end(kind, message, message == "gone")
			if tick(); queued(kind) != 0 {
				t.Errorf("%s: repeated at once after %q", kind, message)
			}
			later(kind)
			tick()
		}
		if queued(kind) != 1 {
			t.Errorf("%s: no fourth try", kind)
		}
		end(kind, api.AgentStoppedMessage, false)
		later(kind)
		if tick(); queued(kind) != 0 {
			t.Errorf("%s: more than four tries in one interval", kind)
		}
		// One that failed with a result counts as done.
		x.exec(t, `DELETE FROM runs WHERE kind=$1`, kind)
		tick()
		end(kind, "3 problems found", false)
		later(kind)
		if tick(); queued(kind) != 0 {
			t.Errorf("%s: repeated although it had a result", kind)
		}
	}
}
