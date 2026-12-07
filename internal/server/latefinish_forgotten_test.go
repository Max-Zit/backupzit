package server_test

import (
	"errors"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// 0.71 S16: the late result of a run the console ended already is not
// taken, but the backups its retention removed are marked removed: they
// are gone from the storage and must not stay listed as restore points.
func TestLateResultOfEndedRunAppliesForgotten(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "0.70.0"); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	aid := agents[0].ID
	target, _ := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	other, _ := e.store.CreateTarget(ctx, server.Target{Name: "offsite", Kind: "local", URL: t.TempDir()})
	jid, err := e.store.CreateJob(ctx, server.Job{AgentID: aid, TargetID: target, Name: "files", Paths: []string{"/srv"}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	rid, err := e.store.QueueBackup(ctx, jid, "manual")
	if err != nil {
		t.Fatal(err)
	}
	// Earlier backups in the same repository, and a copy of one elsewhere.
	old := func(snap string, targetID int64) int64 {
		var id int64
		if err := e.pool.QueryRow(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, repo_url, target_id, status, snapshot_id, finished_at)
			SELECT agent_id, job_id, kind, 'manual', repo_url, $3, 'success', $2, now() FROM runs WHERE id=$1 RETURNING id`, rid, snap, targetID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	gone, kept, copied := old("aaaa", target), old("bbbb", target), old("aaaa", other)

	if r, err := e.store.ClaimRun(ctx, aid); err != nil || r == nil || r.ID != rid {
		t.Fatalf("claim: %v %v", r, err)
	}
	// The user stops the run; the agent does not confirm in time and the
	// console ends it.
	if _, err := e.store.CancelRun(ctx, rid, "admin", "Cancelled by admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE runs SET status='cancelled', finished_at=now() WHERE id=$1`, rid); err != nil {
		t.Fatal(err)
	}
	// Then its result arrives: retention had removed one backup.
	err = e.store.FinishRun(ctx, aid, rid, api.RunResult{Status: api.StatusFailed, Forgotten: []string{"aaaa"}})
	if !errors.Is(err, server.ErrNotFound) {
		t.Fatalf("late result: %v, want not found", err)
	}
	expired := func(id int64) bool {
		var x bool
		e.pool.QueryRow(ctx, `SELECT expired FROM runs WHERE id=$1`, id).Scan(&x)
		return x
	}
	if !expired(gone) || expired(kept) || expired(copied) {
		t.Fatalf("expired: removed %v, kept %v, copy elsewhere %v", expired(gone), expired(kept), expired(copied))
	}
	if r, _ := e.store.GetRun(ctx, rid); r.Status != api.StatusCancelled {
		t.Fatalf("the ended run changed: %s", r.Status)
	}

	// Another agent cannot mark backups of this repository removed.
	more := old("cccc", target)
	if err := e.store.FinishRun(ctx, aid+1000, rid, api.RunResult{Status: api.StatusFailed, Forgotten: []string{"cccc"}}); !errors.Is(err, server.ErrNotFound) {
		t.Fatalf("other agent: %v", err)
	}
	if expired(more) {
		t.Fatal("another agent marked backups removed")
	}
}
