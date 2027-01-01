package server_test

import (
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/server"
)

// #185: restore points deleted in the console whose backups are on the
// storage again (undelete on a hardened repository, the locked versions of
// an S3 bucket) are offered by Find existing backups and reactivated: the same run,
// nothing imported twice, an audit entry. One whose backup is really gone
// is neither offered nor reactivated.
func TestReactivateRecoveredPoints(t *testing.T) {
	x := newRemoveEnv(t, "0.42.9")
	ctx := x.e.ctx
	targets, _ := x.e.store.ListTargets(ctx)
	tg := targets[0]
	scan := fmt.Sprintf("/targets/%d/scan", tg.ID)
	page := func(p string) string {
		code, _, body := x.admin.do("GET", p, nil)
		if code != 200 {
			t.Fatalf("%s: %d", p, code)
		}
		return body
	}
	runs, err := x.e.store.ListRuns(ctx, server.RunFilter{AgentID: x.agentID, Limit: 50})
	if err != nil || len(runs) != 3 {
		t.Fatalf("runs: %d %v", len(runs), err)
	}
	oldest, middle, newest := runs[2], runs[1], runs[0]
	if !(oldest.ID < middle.ID && middle.ID < newest.ID) {
		t.Fatalf("run order: %d %d %d", oldest.ID, middle.ID, newest.ID)
	}
	// Both deleted in the console; the oldest is really gone from the
	// storage, the middle one was brought back.
	if _, err := x.e.pool.Exec(ctx, `UPDATE runs SET expired=true WHERE id = ANY($1)`, []int64{oldest.ID, middle.ID}); err != nil {
		t.Fatal(err)
	}
	be, err := backend.Open(ctx, x.repoURL, backend.Options{S3AccessKey: "AK", S3SecretKey: "SK"})
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Open(ctx, be, repo.Password(""))
	if err != nil {
		t.Fatal(err)
	}
	gone, _ := repo.ParseID(oldest.SnapshotID)
	if err := r.RemoveSnapshot(ctx, gone); err != nil {
		t.Fatal(err)
	}
	r.Close()
	countRuns := func() int {
		all, _ := x.e.store.ListRuns(ctx, server.RunFilter{Limit: 500})
		return len(all)
	}
	before := countRuns()

	b := page(scan)
	if !strings.Contains(b, "Back on the storage — reactivate") || !strings.Contains(b, fmt.Sprintf(`name="point" value="%d"`, middle.ID)) ||
		!strings.Contains(b, "Reactivate 1 restore point<") {
		t.Fatalf("recovered point not offered:\n%s", b)
	}
	if strings.Contains(b, fmt.Sprintf(`name="point" value="%d"`, oldest.ID)) {
		t.Fatal("a point whose backup is gone is offered")
	}
	if strings.Contains(b, "The job keeps no restore point this old") {
		t.Fatal("retention warning without a retention")
	}

	// With a retention that keeps only the newest, the point would go again.
	if _, err := x.e.pool.Exec(ctx, `UPDATE jobs SET retention='{"keep_last":1}'`); err != nil {
		t.Fatal(err)
	}
	if b := page(scan); !strings.Contains(b, "The job keeps no restore point this old") {
		t.Fatal("no warning that the job's retention removes the point again")
	}

	own, _ := url.Parse(x.repoURL)
	dir := path.Base(own.Path)
	post := func(ids ...int64) (int, string) {
		form := url.Values{"dir": {dir}}
		for _, id := range ids {
			form.Add("point", fmt.Sprint(id))
		}
		code, loc, _ := x.admin.do("POST", fmt.Sprintf("/targets/%d/reactivate", tg.ID), form)
		return code, loc
	}
	// Only the point that is back changes, however the form is filled.
	code, loc := post(middle.ID, oldest.ID, newest.ID)
	if code != 303 || !strings.Contains(loc, "1+restore+point+reactivated") {
		t.Fatalf("reactivate: %d %s", code, loc)
	}
	for _, c := range []struct {
		id      int64
		expired bool
	}{{oldest.ID, true}, {middle.ID, false}, {newest.ID, false}} {
		run, err := x.e.store.GetRun(ctx, c.id)
		if err != nil || run.Expired != c.expired {
			t.Fatalf("run %d: expired %v, want %v (%v)", c.id, run.Expired, c.expired, err)
		}
	}
	if n := countRuns(); n != before {
		t.Fatalf("%d runs after reactivating, want %d (nothing imported)", n, before)
	}
	audit, _ := x.e.store.ListAudit(ctx, 20)
	found := false
	for _, a := range audit {
		if a.Action == "storage.reactivate" && strings.Contains(a.Detail, fmt.Sprintf("runs %d", middle.ID)) {
			found = true
		}
	}
	if !found {
		t.Fatalf("no audit entry: %+v", audit)
	}

	// Again: nothing left to reactivate, nothing offered.
	if code, loc := post(middle.ID); code != 303 || !strings.Contains(loc, "err=") {
		t.Fatalf("second reactivate: %d %s", code, loc)
	}
	if b := page(scan); strings.Contains(b, "Back on the storage") {
		t.Fatal("still offered after reactivating")
	}
}

// B2: on immutable storage the delete confirmation says until when the
// restore points stay locked and that deleting only hides them; after the
// delete the audit log and the run page say until when they are hidden on
// the storage, and reactivating them (once they are visible again) takes
// that back.
func TestImmutableDeleteSaysHidden(t *testing.T) {
	x := newRemoveEnv(t, "0.42.9")
	ctx := x.e.ctx
	targets, _ := x.e.store.ListTargets(ctx)
	tg := targets[0]
	page := func(p string) string {
		code, _, body := x.admin.do("GET", p, nil)
		if code != 200 {
			t.Fatalf("%s: %d", p, code)
		}
		return body
	}
	backups := fmt.Sprintf("/targets/%d/backups", tg.ID)
	if b := page(backups); strings.Contains(b, "immutable storage") {
		t.Fatal("immutable wording on ordinary storage")
	}
	if _, err := x.e.pool.Exec(ctx, `UPDATE storage_targets SET s3_lock_days=30 WHERE id=$1`, tg.ID); err != nil {
		t.Fatal(err)
	}
	runs, _ := x.e.store.ListRuns(ctx, server.RunFilter{AgentID: x.agentID, Limit: 50})
	oldest := runs[len(runs)-1]
	b := page(backups)
	if !strings.Contains(b, "They are locked on the immutable storage until") || strings.Contains(b, "until their lock ends") ||
		!strings.Contains(b, "These restore points are on immutable storage and stay locked there until") || !strings.Contains(b, `href="/docs/ransomware#deleted-by-mistake"`) {
		t.Fatalf("delete on immutable storage not explained:\n%s", b)
	}

	// What the delete records once the snapshot is removed (the test S3
	// server has no Object Lock, so the delete itself cannot run here):
	// until when the point stays hidden, by the newest backup of its job
	// plus the lock days; without known lock days, until its lock ends.
	if _, err := x.e.pool.Exec(ctx, `UPDATE runs SET expired=true WHERE id=$1`, oldest.ID); err != nil {
		t.Fatal(err)
	}
	if got := x.e.store.MarkHiddenForTest(ctx, tg.ID, x.repoURL, []string{oldest.SnapshotID}, 0); got != "hidden on immutable storage until its lock ends" {
		t.Fatalf("without lock days: %q", got)
	}
	want := runs[0].FinishedAt.AddDate(0, 0, 30).Local().Format("2006-01-02")
	if got := x.e.store.MarkHiddenForTest(ctx, tg.ID, x.repoURL, []string{oldest.SnapshotID}, 30); got != "hidden on immutable storage until "+want {
		t.Fatalf("hidden: %q, want until %s (newest backup of the job + 30 days)", got, want)
	}
	run := fmt.Sprintf("/runs/%d", oldest.ID)
	if b := page(run); !strings.Contains(b, "It is hidden on immutable storage until") || strings.Contains(b, "removed by the job's retention policy") {
		t.Fatal("the run page does not say the restore point is hidden on immutable storage")
	}

	// Still on the storage (as after an undelete), then reactivated: an
	// ordinary restore point again.
	// (Object Lock off again: the test S3 server cannot open the repository
	// with it.)
	if _, err := x.e.pool.Exec(ctx, `UPDATE storage_targets SET s3_lock_days=0 WHERE id=$1`, tg.ID); err != nil {
		t.Fatal(err)
	}
	own, _ := url.Parse(x.repoURL)
	if _, loc, _ := x.admin.do("POST", fmt.Sprintf("/targets/%d/reactivate", tg.ID), url.Values{"dir": {path.Base(own.Path)}, "point": {fmt.Sprint(oldest.ID)}}); !strings.Contains(loc, "reactivated") {
		t.Fatalf("reactivate: %s", loc)
	}
	if b := page(run); strings.Contains(b, "hidden on immutable storage") {
		t.Fatal("still hidden after reactivating")
	}
	var hidden *time.Time
	if err := x.e.pool.QueryRow(ctx, `SELECT hidden_until FROM runs WHERE id=$1`, oldest.ID).Scan(&hidden); err != nil || hidden != nil {
		t.Fatalf("hidden_until after reactivating: %v %v", hidden, err)
	}
}

// X2: a folder the console already knows (here of a removed agent, whose
// runs still hold restore points) is not read by Find existing backups on storage
// that is not immutable: deleted restore points do not come back there,
// and every folder with a retention has expired runs.
func TestFindBackupsSkipsKnownFoldersOnMutableStorage(t *testing.T) {
	x := newRemoveEnv(t, "0.42.9")
	ctx := x.e.ctx
	targets, _ := x.e.store.ListTargets(ctx)
	runs, err := x.e.store.ListRuns(ctx, server.RunFilter{AgentID: x.agentID, Limit: 50})
	if err != nil || len(runs) != 3 {
		t.Fatalf("runs: %d %v", len(runs), err)
	}
	if _, err := x.e.pool.Exec(ctx, `UPDATE runs SET expired=true WHERE id=$1`, runs[1].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := x.e.pool.Exec(ctx, `UPDATE agents SET removed_at=now() WHERE id=$1`, x.agentID); err != nil {
		t.Fatal(err)
	}
	code, _, b := x.admin.do("GET", fmt.Sprintf("/targets/%d/scan", targets[0].ID), nil)
	if code != 200 || !strings.Contains(b, "already in the console: 1") {
		t.Fatalf("scan: %d\n%s", code, b)
	}
	if strings.Contains(b, "Back on the storage") {
		t.Fatal("a known folder on storage that is not immutable was read")
	}
}

// X2: on a hardened repository a known folder is read when the snapshot
// file of one of its expired runs is there (listed by name first), and the
// restore point is offered; without such a file it is not.
func TestFindBackupsReadsKnownFolderOnHardened(t *testing.T) {
	v := newHardenedVault(t)
	e, ctx := v.e, v.e.ctx
	src := filepath.Join(t.TempDir(), "data")
	writeTree(t, src)
	jobID, _ := e.store.CreateJob(ctx, server.Job{AgentID: v.agentID, TargetID: v.targetID, Name: "to vault", Paths: []string{src}, Enabled: true})
	var runs []server.Run
	for i := 0; i < 2; i++ {
		id, _ := e.store.QueueBackup(ctx, jobID, "manual")
		runAgent(t, v.ag)
		run, _ := e.store.GetRun(ctx, id)
		if run.Status != api.StatusSuccess || run.SnapshotID == "" {
			t.Fatalf("backup: %s %q", run.Status, run.Message)
		}
		runs = append(runs, run)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE runs SET expired=true WHERE id=$1`, runs[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE agents SET removed_at=now() WHERE id=$1`, v.agentID); err != nil {
		t.Fatal(err)
	}
	offered := func() bool {
		code, _, b := v.admin.do("GET", fmt.Sprintf("/targets/%d/scan", v.targetID), nil)
		if code != 200 || !strings.Contains(b, "already in the console: 1") {
			t.Fatalf("scan: %d\n%s", code, b)
		}
		return strings.Contains(b, fmt.Sprintf(`name="point" value="%d"`, runs[0].ID))
	}
	if !offered() {
		t.Fatal("the expired restore point whose snapshot is on the hardened repository is not offered")
	}
	if err := os.Remove(filepath.Join(v.dir(runs[0].RepoURL), "snapshots", runs[0].SnapshotID)); err != nil {
		t.Fatal(err)
	}
	if offered() {
		t.Fatal("offered without its snapshot file")
	}
}
