package server_test

import (
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/server"
)

// #111: after an edit that makes a job back up more, the agent is told so
// for the job's next backup only, and the console does not flag that
// backup for its new data.
func TestScopeGrewForNextBackupOnly(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := e.store.EnrollAgent(ctx, api.EnrollRequest{Token: token, Hostname: "fs1", OS: "linux", Arch: "amd64", Version: "0.64.0"}); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	target, _ := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	jobID, err := e.store.CreateJob(ctx, server.Job{AgentID: agents[0].ID, TargetID: target, Name: "data", Paths: []string{"/srv/a"}, Enabled: true,
		Retention: repo.RetentionPolicy{KeepLast: 10}})
	if err != nil {
		t.Fatal(err)
	}
	finished := func(stats string) int64 {
		var id int64
		if err := e.pool.QueryRow(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, status, repo_url, target_id, snapshot_id, stats, queued_at, started_at, finished_at)
			VALUES($1,$2,'backup','schedule','success','',$3,'abcd',$4::jsonb,now(),now(),now()) RETURNING id`, agents[0].ID, jobID, target, stats).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	normal := `{"files":1000,"files_new":2,"files_changed":10,"bytes_added":20971520,"bytes_stored":8388608}`
	for range 3 {
		finished(normal)
	}
	handed := func() *api.Run {
		e.pool.Exec(ctx, `UPDATE runs SET status='failed' WHERE status='queued'`)
		rid, err := e.store.QueueBackup(ctx, jobID, "manual")
		if err != nil {
			t.Fatal(err)
		}
		ar, err := e.srv.APIRun(ctx, rid)
		if err != nil {
			t.Fatal(err)
		}
		return ar
	}
	if ar := handed(); ar.ScopeGrew || len(ar.RecentStats) != 3 {
		t.Fatalf("before the edit: scope grew %v, history %d", ar.ScopeGrew, len(ar.RecentStats))
	}
	j, _ := e.store.GetJob(ctx, jobID)
	j.Paths = []string{"/srv/a", "/srv/b"}
	if err := e.store.UpdateJob(ctx, j); err != nil {
		t.Fatal(err)
	}
	if ar := handed(); !ar.ScopeGrew {
		t.Error("the agent is not told that the job grew")
	}
	// The first backup after the edit: 4000 new files, 3 GiB.
	big := finished(`{"files":5000,"files_new":4000,"files_changed":12,"bytes_added":3221225472,"bytes_stored":1073741824}`)
	if err := e.store.CheckAnomaly(ctx, big); err != nil {
		t.Fatal(err)
	}
	run, _ := e.store.GetRun(ctx, big)
	if run.Anomaly != "" {
		t.Errorf("the first backup after the job grew is flagged: %s", run.Anomaly)
	}
	if want := "Not flagged as suspicious for its new data"; !strings.Contains(run.Message, want) {
		t.Errorf("message %q does not say why", run.Message)
	}
	if ar := handed(); ar.ScopeGrew {
		t.Error("the job still counts as grown after its next backup")
	}
}
