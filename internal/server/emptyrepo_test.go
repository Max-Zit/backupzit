package server_test

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/server"
	"github.com/max-zit/backupzit/internal/testutil"
)

// s3Fixture is an S3 target with one agent that made one backup.
type s3Fixture struct {
	e        *env
	s3       *testutil.S3Server
	mc       *minio.Client
	targetID int64
	agentID  int64
	runID    int64
	repoURL  string
	snap     repo.ID
}

func newS3Fixture(t *testing.T, versioned bool) *s3Fixture {
	t.Helper()
	e := setup(t)
	ctx := e.ctx
	s3, err := testutil.StartS3Server("backups")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s3.Close)
	mc, err := minio.New(s3.Host, &minio.Options{Creds: credentials.NewStaticV4("AK", "SK", "")})
	if err != nil {
		t.Fatal(err)
	}
	if versioned {
		if err := mc.EnableVersioning(ctx, "backups"); err != nil {
			t.Fatal(err)
		}
	}
	f := &s3Fixture{e: e, s3: s3, mc: mc}
	f.targetID, err = e.store.CreateTarget(ctx, server.Target{Name: "offsite", Kind: "s3", URL: "s3://" + s3.Host + "/backups/files?tls=false", S3AccessKey: "AK", S3SecretKey: "SK"})
	if err != nil {
		t.Fatal(err)
	}
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "0.70.0"); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	f.agentID = agents[0].ID
	if err := e.store.TouchAgent(ctx, f.agentID, api.PollRequest{Hostname: "fs1", OS: "Windows Server 2022"}, ""); err != nil {
		t.Fatal(err)
	}
	jobID, err := e.store.CreateJob(ctx, server.Job{AgentID: f.agentID, TargetID: f.targetID, Name: "docs", Paths: []string{`C:\docs`}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	f.runID, _ = e.store.QueueBackup(ctx, jobID, "manual")
	run, err := e.store.ClaimRun(ctx, f.agentID)
	if err != nil || run == nil {
		t.Fatalf("claim: %+v %v", run, err)
	}
	f.repoURL = run.RepoURL
	r := f.openRepo(t, true)
	defer r.Close()
	data, _, err := r.SaveBlob(ctx, repo.DataBlob, []byte(strings.Repeat("file ", 4000)))
	if err != nil {
		t.Fatal(err)
	}
	tree, err := r.SaveTree(ctx, &repo.Tree{Nodes: []repo.Node{{Name: "f", Type: repo.NodeFile, Size: 1, Content: []repo.ID{data}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	sn := &repo.Snapshot{Time: time.Now(), Hostname: "fs1", Tree: tree, Tags: []string{fmt.Sprintf("job:%d", jobID)}}
	if f.snap, err = r.SaveSnapshot(ctx, sn); err != nil {
		t.Fatal(err)
	}
	if err := e.store.FinishRun(ctx, f.agentID, f.runID, api.RunResult{Status: api.StatusSuccess, SnapshotID: f.snap.String()}); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *s3Fixture) openRepo(t *testing.T, create bool) *repo.Repository {
	t.Helper()
	be, err := backend.Open(f.e.ctx, f.repoURL, backend.Options{S3AccessKey: "AK", S3SecretKey: "SK"})
	if err != nil {
		t.Fatal(err)
	}
	var r *repo.Repository
	if create {
		r, err = repo.Init(f.e.ctx, be, repo.Password(""))
	} else {
		r, err = repo.Open(f.e.ctx, be, repo.Password(""))
	}
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// prefix is the repository's folder in the bucket.
func (f *s3Fixture) prefix(t *testing.T) string {
	u, err := url.Parse(f.repoURL)
	if err != nil {
		t.Fatal(err)
	}
	_, p, _ := strings.Cut(strings.Trim(u.Path, "/"), "/")
	return p + "/"
}

// versions counts the versions and delete markers below the repository.
func (f *s3Fixture) versions(t *testing.T) int {
	t.Helper()
	n := 0
	for obj := range f.mc.ListObjects(f.e.ctx, "backups", minio.ListObjectsOptions{Prefix: f.prefix(t), Recursive: true, WithVersions: true}) {
		if obj.Err != nil {
			t.Fatal(obj.Err)
		}
		n++
	}
	return n
}

// waitAudit waits for an audit entry of action whose detail has want.
func waitAudit(t *testing.T, e *env, action, want string) string {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		entries, _ := e.store.ListAudit(context.Background(), 100)
		for _, x := range entries {
			if x.Action == action && strings.Contains(x.Detail, want) {
				return x.Detail
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	entries, _ := e.store.ListAudit(context.Background(), 20)
	t.Fatalf("no %s audit entry with %q: %+v", action, want, entries)
	return ""
}

// #130 V4: a repository without restore points can be deleted on the
// storage: by an administrator with password, not while a restore point
// is still on the storage or an agent's clock is too far off (S29).
func TestEmptyRepositoryDelete(t *testing.T) {
	f := newS3Fixture(t, true)
	e, ctx := f.e, f.e.ctx
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	pagePath := fmt.Sprintf("/targets/%d/backups", f.targetID)
	delPath := fmt.Sprintf("/targets/%d/repos/delete", f.targetID)
	del := func(c *client, pw string) string {
		t.Helper()
		_, loc, _ := c.do("POST", delPath, url.Values{"repo": {f.repoURL}, "reauth_password": {pw}})
		loc, _ = url.QueryUnescape(loc)
		return loc
	}
	// A repository with a restore point is not offered.
	if _, _, b := admin.do("GET", pagePath, nil); strings.Contains(b, "/repos/delete") {
		t.Fatal("a repository with restore points can be deleted")
	}
	if loc := del(admin, "admin-pass-123"); !strings.Contains(loc, "err=") {
		t.Fatalf("delete of a repository with restore points: %s", loc)
	}

	// The console counts its restore point as expired, but the snapshot is
	// still on the storage: nothing is deleted.
	if _, err := e.pool.Exec(ctx, `UPDATE runs SET expired=true WHERE id=$1`, f.runID); err != nil {
		t.Fatal(err)
	}
	if _, _, b := admin.do("GET", pagePath, nil); !strings.Contains(b, "/repos/delete") {
		t.Fatal("the empty repository has no Delete action")
	}
	if loc := del(admin, "admin-pass-123"); !strings.Contains(loc, "msg=") {
		t.Fatalf("delete: %s", loc)
	}
	waitAudit(t, e, "storage.repo_delete", "restore points the console does not know about")
	r := f.openRepo(t, false)
	if err := r.RemoveSnapshot(ctx, f.snap); err != nil {
		t.Fatal(err)
	}
	_ = r.Close()

	// S29: an agent that uses the repository has a clock 20 minutes off.
	e.srv.SetAgentClockOffset(f.agentID, 20*time.Minute)
	if loc := del(admin, "admin-pass-123"); !strings.Contains(loc, "err=") || !strings.Contains(loc, "clock of fs1") {
		t.Fatalf("delete while the agent's clock is off: %s", loc)
	}
	e.srv.SetAgentClockOffset(f.agentID, time.Minute)

	// Wrong password; a viewer.
	if loc := del(admin, "wrong"); !strings.Contains(loc, "err=") {
		t.Fatalf("delete with a wrong password: %s", loc)
	}
	if _, err := e.store.CreateUser(ctx, server.User{Username: "viewer1", DisplayName: "Viewer", Role: "viewer"}, "viewer-pass-123"); err != nil {
		t.Fatal(err)
	}
	viewer := newClient(t, e)
	viewer.login("viewer1", "viewer-pass-123")
	if code, _, _ := viewer.do("POST", delPath, url.Values{"repo": {f.repoURL}, "reauth_password": {"viewer-pass-123"}}); code != 403 {
		t.Errorf("viewer: %d", code)
	}
	if f.versions(t) == 0 {
		t.Fatal("deleted before the confirmation")
	}

	// A file deleted before 0.71 that only got a delete marker.
	if _, err := f.mc.PutObject(ctx, "backups", f.prefix(t)+"data/zz/old", strings.NewReader("old"), 3, minio.PutObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := f.mc.RemoveObject(ctx, "backups", f.prefix(t)+"data/zz/old", minio.RemoveObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	if loc := del(admin, "admin-pass-123"); !strings.Contains(loc, "msg=") {
		t.Fatalf("delete: %s", loc)
	}
	detail := waitAudit(t, e, "storage.repo_delete", "repository deleted")
	if !strings.Contains(detail, "hidden old versions freed") {
		t.Errorf("result %q does not name the freed old versions", detail)
	}
	if n := f.versions(t); n != 0 {
		t.Errorf("%d versions or delete markers left below the repository", n)
	}
	if _, _, b := admin.do("GET", pagePath, nil); strings.Contains(b, "Repositories without restore points") {
		t.Error("the deleted repository is still listed")
	}
}

// 0.75 review S3: a repository without restore points is not deleted
// while an interrupted files backup in it can still be recovered (#151):
// the page says why instead of offering Delete, a crafted request is
// refused, and recover notes on the storage that the console has no run
// for stop the deletion under the lock.
func TestEmptyRepositoryKeptWhileRecoverable(t *testing.T) {
	f := newS3Fixture(t, false)
	e, ctx := f.e, f.e.ctx
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	pagePath := fmt.Sprintf("/targets/%d/backups", f.targetID)
	delPath := fmt.Sprintf("/targets/%d/repos/delete", f.targetID)
	del := func() string {
		t.Helper()
		_, loc, _ := admin.do("POST", delPath, url.Values{"repo": {f.repoURL}, "reauth_password": {"admin-pass-123"}})
		loc, _ = url.QueryUnescape(loc)
		return loc
	}
	if _, err := e.pool.Exec(ctx, `UPDATE runs SET expired=true WHERE id=$1`, f.runID); err != nil {
		t.Fatal(err)
	}
	r := f.openRepo(t, false)
	if err := r.RemoveSnapshot(ctx, f.snap); err != nil {
		t.Fatal(err)
	}
	// A later backup of the job failed an hour ago, before its restore
	// point: what it uploaded can be recovered.
	var failed int64
	if err := e.pool.QueryRow(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, repo_url, target_id, status, queued_at, started_at, finished_at)
		SELECT agent_id, job_id, kind, 'schedule', repo_url, target_id, 'failed', now()-interval '2 hours', now()-interval '2 hours', now()-interval '1 hour'
		FROM runs WHERE id=$1 RETURNING id`, f.runID).Scan(&failed); err != nil {
		t.Fatal(err)
	}
	_, _, b := admin.do("GET", pagePath, nil)
	if !strings.Contains(b, "Repositories without restore points") || strings.Contains(b, "/repos/delete") || !strings.Contains(b, "can still be recovered until") {
		t.Fatal("the repository with a recoverable backup is offered for deletion or not explained")
	}
	if loc := del(); !strings.Contains(loc, "err=") || !strings.Contains(loc, "can still be recovered") {
		t.Fatalf("delete while recoverable: %s", loc)
	}
	// Its agent reported that the note names folders: still kept. That it
	// names none: nothing to recover, deletable (0.75 cross-review).
	for _, c := range []struct {
		details string
		kept    bool
	}{
		{`{"noted_folders":3}`, true},
		{`{"noted_folders":0}`, false},
	} {
		if _, err := e.pool.Exec(ctx, `UPDATE runs SET details=$2::jsonb WHERE id=$1`, failed, c.details); err != nil {
			t.Fatal(err)
		}
		_, _, b := admin.do("GET", pagePath, nil)
		if kept := !strings.Contains(b, "/repos/delete") && strings.Contains(b, "can still be recovered until"); kept != c.kept {
			t.Errorf("%s: repository kept=%v", c.details, kept)
		}
	}
	if _, err := e.pool.Exec(ctx, `UPDATE runs SET details=NULL WHERE id=$1`, failed); err != nil {
		t.Fatal(err)
	}
	// Dismissed: deletable again.
	if _, err := e.pool.Exec(ctx, `UPDATE runs SET recover_state='dismissed' WHERE id=$1`, failed); err != nil {
		t.Fatal(err)
	}
	if _, _, b := admin.do("GET", pagePath, nil); !strings.Contains(b, "/repos/delete") {
		t.Fatal("a dismissed recovery still keeps the repository")
	}
	// A note on the storage the console knows nothing about (another
	// console's run, or written after the run was reported): not deleted.
	tree, err := r.SaveTree(ctx, &repo.Tree{})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	noter := repo.NewRecoverNoter(r, repo.RecoverNote{Run: 999}, time.Hour, nil)
	noter.FolderDone([]string{"C", "docs"}, tree)
	if n := noter.Finish(ctx, false); n != 1 {
		t.Fatalf("note names %d folders", n)
	}
	_ = r.Close()
	if loc := del(); !strings.Contains(loc, "msg=") {
		t.Fatalf("delete: %s", loc)
	}
	waitAudit(t, e, "storage.repo_delete", "can still be recovered until")
	if f.versions(t) == 0 {
		t.Fatal("the repository was deleted although a recover note keeps its data")
	}
}
