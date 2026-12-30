package server_test

import (
	"fmt"
	"testing"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/server"
)

// A copy job lists the newest copy of each run only: the others are not
// offered as backups the console does not know. Those of a failed run, of a
// deleted job and of another console are.
func TestOwnCopiesAreNotOffered(t *testing.T) {
	x := newRemoveEnv(t, "0.86.0")
	ctx := x.e.ctx
	targets, _ := x.e.store.ListTargets(ctx)
	jobs, _ := x.e.store.ListJobs(ctx)
	src := jobs[0].ID
	copyJob, err := x.e.store.CreateJob(ctx, server.Job{Kind: server.JobCopy, AgentID: x.agentID, TargetID: targets[0].ID, Name: "Copy", SourceJobID: &src, Enabled: true})
	if err != nil {
		// The same storage is refused as the destination: only the row counts here.
		copyJob = int64(x.e.count(t, `INSERT INTO jobs(agent_id, target_id, name, kind, source_job_id, paths) VALUES($1,$2,'Copy','copy',$3,'{}') RETURNING id`, x.agentID, targets[0].ID, src))
	}
	run := func(status string) int64 {
		return int64(x.e.count(t, `INSERT INTO runs(agent_id, job_id, target_id, repo_url, kind, status, trigger, finished_at) VALUES($1,$2,$3,$4,'copy',$5,'schedule',now()) RETURNING id`,
			x.agentID, copyJob, targets[0].ID, x.repoURL, status))
	}
	good, bad := run("success"), run("failed")
	be, err := backend.Open(ctx, x.repoURL, backend.Options{S3AccessKey: "AK", S3SecretKey: "SK"})
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Open(ctx, be, repo.Password(""))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	sns, err := r.ListSnapshots(ctx)
	if err != nil {
		t.Fatal(err)
	}
	add := func(run, job int64, more ...string) {
		t.Helper()
		if _, err := r.SaveSnapshot(ctx, &repo.Snapshot{Time: sns[0].Time, Tree: sns[0].Tree, Hostname: x.host, Tags: append([]string{fmt.Sprintf("run:%d", run), fmt.Sprintf("job:%d", job)}, more...)}); err != nil {
			t.Fatal(err)
		}
	}
	offered := func() int {
		t.Helper()
		res, err := x.e.srv.ScanTargetForTest(ctx, targets[0])
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	add(good, copyJob, repo.CopyOfTag+sns[0].ID.String())
	if n := offered(); n != 0 {
		t.Errorf("%d copies of the console's own copy job offered", n)
	}
	add(bad, copyJob, repo.CopyOfTag+sns[0].ID.String())
	add(good, copyJob+50, repo.CopyOfTag+sns[0].ID.String())
	add(good, copyJob) // no copy
	if n := offered(); n != 3 {
		t.Errorf("%d backups offered, want 3", n)
	}
	if _, err := x.e.pool.Exec(ctx, `UPDATE runs SET job_id=NULL WHERE job_id=$1`, copyJob); err != nil {
		t.Fatal(err)
	}
	if n := offered(); n != 4 {
		t.Errorf("%d backups offered after the job was deleted, want 4", n)
	}
}
