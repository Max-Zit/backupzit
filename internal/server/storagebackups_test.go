package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/server"
	"github.com/max-zit/backupzit/internal/testutil"
)

// #89: the storage page lists the backups other than VM backups by
// computer and job, marks those of deleted jobs, and deletes restore points
// like the VM backups page; database backups of an existing job stay for
// its retention (the log chain).
func TestStorageBackups(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	s3, err := testutil.StartS3Server("backups")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s3.Close)
	targetID, err := e.store.CreateTarget(ctx, server.Target{Name: "offsite", Kind: "s3", URL: "s3://" + s3.Host + "/backups/files?tls=false", S3AccessKey: "AK", S3SecretKey: "SK"})
	if err != nil {
		t.Fatal(err)
	}
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "0.65.0"); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	a := agents[0]
	if err := e.store.TouchAgent(ctx, a.ID, api.PollRequest{Hostname: "fs1", OS: "Windows Server 2022"}, ""); err != nil {
		t.Fatal(err)
	}
	newJob := func(name string) int64 {
		t.Helper()
		id, err := e.store.CreateJob(ctx, server.Job{AgentID: a.ID, TargetID: targetID, Name: name, Paths: []string{`C:\` + name}, Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	docs, old, db := newJob("docs"), newJob("old"), newJob("db")
	var r *repo.Repository
	var repoURL string
	runOf := map[string]int64{}
	backup := func(name string, jobID int64) {
		t.Helper()
		runID, _ := e.store.QueueBackup(ctx, jobID, "manual")
		run, err := e.store.ClaimRun(ctx, a.ID)
		if err != nil || run == nil || run.ID != runID {
			t.Fatalf("claim: %+v %v", run, err)
		}
		if r == nil {
			repoURL = run.RepoURL
			be, err := backend.Open(ctx, run.RepoURL, backend.Options{S3AccessKey: "AK", S3SecretKey: "SK"})
			if err != nil {
				t.Fatal(err)
			}
			if r, err = repo.Init(ctx, be, repo.Password("")); err != nil {
				t.Fatal(err)
			}
		}
		data, _, err := r.SaveBlob(ctx, repo.DataBlob, []byte(strings.Repeat("file of "+name+" ", 4000)))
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
		if _, err := r.SaveSnapshot(ctx, sn); err != nil {
			t.Fatal(err)
		}
		stats, _ := json.Marshal(repo.SnapshotStats{Bytes: 5 << 20, BytesStored: 3 << 20})
		if err := e.store.FinishRun(ctx, a.ID, runID, api.RunResult{Status: api.StatusSuccess, SnapshotID: sn.ID.String(), Stats: stats}); err != nil {
			t.Fatal(err)
		}
		runOf[name] = runID
		time.Sleep(10 * time.Millisecond)
	}
	backup("docs1", docs)
	backup("docs2", docs)
	backup("old1", old)
	backup("full", db)
	backup("log", db)
	_ = r.Close()
	// The database job's runs: a full and a log backup (a chain).
	if _, err := e.pool.Exec(ctx, `UPDATE runs SET kind=CASE WHEN id=$1 THEN 'sql-backup' ELSE 'sql-log' END WHERE id IN ($1,$2)`, runOf["full"], runOf["log"]); err != nil {
		t.Fatal(err)
	}
	if err := e.store.DeleteJob(ctx, old); err != nil { // its backups stay on the storage
		t.Fatal(err)
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	page := func() string {
		t.Helper()
		code, _, b := admin.do("GET", fmt.Sprintf("/targets/%d/backups", targetID), nil)
		if code != 200 {
			t.Fatalf("page: %d", code)
		}
		return b
	}
	box := func(name string) string { return fmt.Sprintf(`name="run" value="%d"`, runOf[name]) }
	b := page()
	for _, want := range []string{"fs1", "docs", "old", "1 without a job", "5.0 MiB", "3.0 MiB", ">log<", "the log chain stays restorable"} {
		if !strings.Contains(b, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Count(b, ">no job<") != 1 || strings.Index(b, ">no job<") > strings.Index(b, "· docs") {
		t.Error("the backups without a job are not marked, or not listed first")
	}
	for _, name := range []string{"docs1", "docs2", "old1"} {
		if !strings.Contains(b, box(name)) {
			t.Errorf("no checkbox for %s", name)
		}
	}
	for _, name := range []string{"full", "log"} {
		if strings.Contains(b, box(name)) {
			t.Errorf("database backup %s of an existing job can be ticked", name)
		}
	}
	if _, _, list := admin.do("GET", "/targets", nil); !strings.Contains(list, fmt.Sprintf(`href="/targets/%d/backups"`, targetID)) {
		t.Error("the storage list does not link the page")
	}

	del := func(runs ...int64) string {
		form := url.Values{"reauth_password": {"admin-pass-123"}}
		for _, id := range runs {
			form.Add("run", fmt.Sprint(id))
		}
		_, loc, _ := admin.do("POST", fmt.Sprintf("/targets/%d/backups/delete", targetID), form)
		return loc
	}
	if loc := del(runOf["full"]); !strings.Contains(loc, "err=") {
		t.Errorf("deleting a database backup of an existing job: %s", loc)
	}
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/targets/%d/backups/delete", targetID), url.Values{"run": {fmt.Sprint(runOf["old1"])}, "reauth_password": {"wrong"}}); !strings.Contains(loc, "err=") {
		t.Errorf("deleting with a wrong password: %s", loc)
	}
	if loc := del(runOf["docs1"], runOf["old1"]); !strings.Contains(loc, "msg=") {
		t.Fatalf("delete: %s", loc)
	}
	deadline := time.Now().Add(30 * time.Second)
	var results []string
	for len(results) == 0 && time.Now().Before(deadline) {
		entries, _ := e.store.ListAudit(ctx, 50)
		for _, x := range entries {
			if x.Action == "storage.backups" {
				results = append(results, x.Detail)
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if len(results) != 1 || !strings.Contains(results[0], "deleted 2 restore points, freed") || !strings.Contains(results[0], "fs1: docs") || !strings.Contains(results[0], "fs1: old") {
		t.Fatalf("results %q", results)
	}
	be, _ := backend.Open(ctx, repoURL, backend.Options{S3AccessKey: "AK", S3SecretKey: "SK"})
	r2, err := repo.Open(context.Background(), be, repo.Password(""))
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	if sns, _ := r2.ListSnapshots(ctx); len(sns) != 3 {
		t.Fatalf("%d snapshots left, want 3 (docs2, full, log)", len(sns))
	}
	for _, name := range []string{"docs1", "old1"} {
		if run, _ := e.store.GetRun(ctx, runOf[name]); !run.Expired {
			t.Errorf("the run of deleted %s is not marked expired", name)
		}
	}
	if b := page(); strings.Contains(b, ">no job<") || strings.Contains(b, box("docs1")) || !strings.Contains(b, box("docs2")) {
		t.Error("the page still lists deleted restore points")
	}

	// With the database job gone, its backups can go too.
	if err := e.store.DeleteJob(ctx, db); err != nil {
		t.Fatal(err)
	}
	if b := page(); !strings.Contains(b, box("full")) || !strings.Contains(b, box("log")) {
		t.Error("database backups of a deleted job cannot be ticked")
	}

	// A viewer sees the list but cannot delete.
	if _, err := e.store.CreateUser(ctx, server.User{Username: "viewer1", DisplayName: "Viewer", Role: "viewer"}, "viewer-pass-123"); err != nil {
		t.Fatal(err)
	}
	viewer := newClient(t, e)
	viewer.login("viewer1", "viewer-pass-123")
	if code, _, b := viewer.do("GET", fmt.Sprintf("/targets/%d/backups", targetID), nil); code != 200 || strings.Contains(b, `name="run"`) {
		t.Errorf("viewer: %d, form shown %v", code, strings.Contains(b, `name="run"`))
	}
	viewer.do("POST", fmt.Sprintf("/targets/%d/backups/delete", targetID), url.Values{"run": {fmt.Sprint(runOf["docs2"])}, "reauth_password": {"viewer-pass-123"}})
	time.Sleep(200 * time.Millisecond)
	if run, _ := e.store.GetRun(ctx, runOf["docs2"]); run.Expired {
		t.Error("a viewer deleted a restore point")
	}

	// Retention paused after a suspicious backup: nothing of that job goes.
	if _, err := e.pool.Exec(ctx, `UPDATE jobs SET retention_hold=true WHERE id=$1`, docs); err != nil {
		t.Fatal(err)
	}
	if loc := del(runOf["docs2"]); !strings.Contains(loc, "err=") || !strings.Contains(loc, "paused") {
		t.Errorf("deleting while retention is paused: %s", loc)
	}

	// #126: when every restore point of a repository is gone, the page
	// still names the repository instead of hiding it.
	if strings.Contains(page(), "Repositories without restore points") {
		t.Error("a repository with restore points is listed as empty")
	}
	if _, err := e.pool.Exec(ctx, `UPDATE runs SET expired=true WHERE target_id=$1`, targetID); err != nil {
		t.Fatal(err)
	}
	if b := page(); !strings.Contains(b, "Repositories without restore points") || !strings.Contains(b, "kept for this agent") {
		t.Error("the empty repository is not listed")
	}
}
