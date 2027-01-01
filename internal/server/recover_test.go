package server_test

import (
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/server"
)

// #151: the run page of a files backup that failed before its snapshot
// offers to recover what it uploaded; the recovery adds a restore point
// marked recovered, the offer can be dismissed instead, and the rights
// are those of running backups (recover) and managing jobs (dismiss).
func TestRecoverInterruptedBackup(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	cfg, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test")
	if err != nil {
		t.Fatal(err)
	}
	ag := agent.New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), "test")
	ag.VSS = false
	agents, _ := e.store.ListAgents(ctx)
	store := filepath.Join(t.TempDir(), "nas")
	target, _ := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: store})
	src := t.TempDir()
	os.WriteFile(filepath.Join(src, "a.txt"), []byte(strings.Repeat("backup data ", 5000)), 0o644)
	jobID, _ := e.store.CreateJob(ctx, server.Job{AgentID: agents[0].ID, TargetID: target, Name: "docs", Paths: []string{src}, Enabled: true})
	for _, u := range []struct{ name, role string }{{"help", "restore"}, {"look", "viewer"}} {
		if _, err := e.store.CreateUser(ctx, server.User{Username: u.name, DisplayName: u.name, Role: u.role}, u.name+"-pass-123"); err != nil {
			t.Fatal(err)
		}
	}
	help, look := newClient(t, e), newClient(t, e)
	help.login("help", "help-pass-123")
	look.login("look", "look-pass-123")

	e.store.QueueBackup(ctx, jobID, "manual")
	runAgent(t, ag)
	var snapDir string
	filepath.WalkDir(store, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() && d.Name() == "snapshots" {
			snapDir = p
		}
		return nil
	})
	if snapDir == "" {
		t.Fatal("no snapshots folder")
	}
	// interrupted runs a backup that uploads everything but cannot save its
	// snapshot (its folder is a file meanwhile), like one cut off at the end.
	n := 0
	interrupted := func() server.Run {
		t.Helper()
		n++
		os.WriteFile(filepath.Join(src, fmt.Sprintf("new%d.txt", n)), []byte(strings.Repeat(fmt.Sprintf("new data %d ", n), 3000)), 0o644)
		if err := os.Rename(snapDir, snapDir+".away"); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(snapDir, []byte("x"), 0o600)
		e.store.QueueBackup(ctx, jobID, "manual")
		runAgent(t, ag)
		os.Remove(snapDir)
		if err := os.Rename(snapDir+".away", snapDir); err != nil {
			t.Fatal(err)
		}
		runs, _ := e.store.ListRuns(ctx, server.RunFilter{JobID: jobID, Limit: 1})
		r, err := e.store.GetRun(ctx, runs[0].ID) // with its details
		if err != nil {
			t.Fatal(err)
		}
		if r.Kind != "backup" || r.Status != "failed" || r.SnapshotID != "" || !strings.Contains(strings.ReplaceAll(string(r.Details), " ", ""), `"noted_folders":1`) {
			t.Fatalf("interrupted backup: %s %s %q %s", r.Kind, r.Status, r.Message, r.Details)
		}
		return r
	}
	failed := interrupted()
	page := fmt.Sprintf("/runs/%d", failed.ID)
	recoverURL, dismissURL := page+"/recover", page+"/recover-dismiss"

	if _, _, body := admin.do("GET", page, nil); !strings.Contains(body, `action="`+recoverURL+`"`) || !strings.Contains(body, `action="`+dismissURL+`"`) {
		t.Fatal("the run page offers no recovery")
	} else if !strings.Contains(body, "Prune keeps them until") || !strings.Contains(body, "Folders noted by the backup: 1.") {
		t.Error("the offer of a noted backup does not say until when prune keeps the folders")
	}
	// Without a reported note (an older agent, or one that stopped before
	// it could say) the offer promises nothing (0.73 review L3).
	e.pool.Exec(ctx, `UPDATE runs SET details=NULL WHERE id=$1`, failed.ID)
	if _, _, body := admin.do("GET", page, nil); strings.Contains(body, "Prune keeps them until") || !strings.Contains(body, "If the backup wrote no note, a prune may already have freed its data") {
		t.Error("the offer of a backup without a reported note promises that prune keeps its folders")
	}
	if _, err := e.pool.Exec(ctx, `UPDATE runs SET details=$2 WHERE id=$1`, failed.ID, string(failed.Details)); err != nil {
		t.Fatal(err)
	}
	if _, _, body := look.do("GET", page, nil); strings.Contains(body, `action="`+recoverURL+`"`) {
		t.Error("a viewer is offered the recovery")
	}
	if code, _, _ := look.do("POST", recoverURL, url.Values{}); code != 403 {
		t.Errorf("a viewer recovering: %d", code)
	}
	if code, _, _ := help.do("POST", dismissURL, url.Values{}); code != 403 {
		t.Errorf("a restore operator dismissing: %d", code)
	}
	// A successful backup offers nothing.
	runs, _ := e.store.ListRuns(ctx, server.RunFilter{JobID: jobID})
	good := runs[len(runs)-1]
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/runs/%d/recover", good.ID), url.Values{}); !strings.Contains(loc, "err=") {
		t.Errorf("recovering a successful backup: %s", loc)
	}

	// The restore operator may recover (it only adds a restore point).
	// Several clicks at once queue one recovery (0.73 review L6).
	locs := make([]string, 8)
	var wg sync.WaitGroup
	for i := range locs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, locs[i], _ = help.do("POST", recoverURL, url.Values{})
		}()
	}
	wg.Wait()
	queued := 0
	for _, l := range locs {
		if strings.Contains(l, "/runs/") && !strings.Contains(l, "err=") {
			queued++
		}
	}
	var recoverRuns int
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM runs WHERE kind='recover' AND recover_of=$1`, failed.ID).Scan(&recoverRuns); err != nil {
		t.Fatal(err)
	}
	if queued != 1 || recoverRuns != 1 {
		t.Fatalf("concurrent clicks queued %d recoveries (%d runs): %v", queued, recoverRuns, locs)
	}
	var loc string
	if _, loc, _ := admin.do("POST", recoverURL, url.Values{}); !strings.Contains(loc, "err=") {
		t.Error("a second recovery was queued while one is waiting")
	}
	runAgent(t, ag)
	runs, _ = e.store.ListRuns(ctx, server.RunFilter{JobID: jobID, Limit: 3})
	rec := runs[0]
	if rec.Kind != "recover" || rec.Status != "success" || !strings.Contains(rec.Message, "Recovered 1 folder") {
		t.Fatalf("recover run: %s %s %q %v", rec.Kind, rec.Status, rec.Message, rec.Errors)
	}
	var point server.Run
	all, _ := e.store.ListRuns(ctx, server.RunFilter{JobID: jobID})
	for _, r := range all {
		if r.Trigger == "recovered" {
			point = r
		}
	}
	if point.ID == 0 || point.Kind != "backup" || point.Status != "warning" || point.SnapshotID == "" || !point.QueuedAt.Before(failed.QueuedAt) {
		t.Fatalf("restore point: %+v", point)
	}
	if latest, _ := e.store.ListRuns(ctx, server.RunFilter{JobID: jobID, Status: "failed", Limit: 1}); len(latest) == 0 || latest[0].ID != failed.ID {
		t.Error("the failed run is no longer listed as failed")
	}
	if _, _, body := admin.do("GET", fmt.Sprintf("/runs/%d", point.ID), nil); !strings.Contains(body, ">recovered</span>") || !strings.Contains(body, fmt.Sprintf(`/runs/%d/files`, point.ID)) {
		t.Error("the restore point page lacks the badge or the file browser")
	}
	if _, _, body := admin.do("GET", fmt.Sprintf("/runs/%d", rec.ID), nil); !strings.Contains(body, filepath.Clean(src)) || !strings.Contains(body, fmt.Sprintf(`href="/runs/%d"`, point.ID)) {
		t.Error("the recover run page lacks the folder or the restore point")
	}
	_, _, body := admin.do("GET", page, nil)
	if strings.Contains(body, `action="`+recoverURL+`"`) || !strings.Contains(body, fmt.Sprintf(`href="/runs/%d"`, point.ID)) {
		t.Error("the failed run still offers the recovery or lacks the link to the restore point")
	}
	if _, loc, _ := admin.do("POST", recoverURL, url.Values{}); !strings.Contains(loc, "err=") {
		t.Error("recovered twice")
	}
	// The restore point restores like any other: the agent restores it.
	rt := t.TempDir()
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/runs/%d/restore", point.ID), url.Values{"agent_id": {fmt.Sprint(agents[0].ID)}, "mode": {"folder"}, "target": {rt}}); strings.Contains(loc, "err=") {
		t.Fatalf("restore the recovered restore point: %s", loc)
	}
	runAgent(t, ag)
	var restored []string
	filepath.WalkDir(rt, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			restored = append(restored, d.Name())
		}
		return nil
	})
	if strings.Join(restored, ",") != "a.txt,new1.txt" {
		t.Errorf("restored %v", restored)
	}

	// Dismissing the offer of a second interrupted backup removes its note.
	failed2 := interrupted()
	// Not while retention is paused after a suspicious backup, like a
	// repair that removes backups (0.73 review L7).
	e.pool.Exec(ctx, `UPDATE jobs SET retention_hold=true WHERE id=$1`, jobID)
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/runs/%d/recover-dismiss", failed2.ID), url.Values{}); !strings.Contains(unflash(loc), "paused after a suspicious backup") {
		t.Errorf("dismissed while retention is paused: %s", unflash(loc))
	}
	e.pool.Exec(ctx, `UPDATE jobs SET retention_hold=false WHERE id=$1`, jobID)
	_, loc, _ = admin.do("POST", fmt.Sprintf("/runs/%d/recover-dismiss", failed2.ID), url.Values{})
	if strings.Contains(loc, "err=") {
		t.Fatalf("dismiss: %s", loc)
	}
	runAgent(t, ag)
	runs, _ = e.store.ListRuns(ctx, server.RunFilter{JobID: jobID, Limit: 1})
	if runs[0].Kind != "recover" || runs[0].Status != "success" || !strings.Contains(runs[0].Message, "dismissed") {
		t.Fatalf("dismiss run: %s %s %q", runs[0].Kind, runs[0].Status, runs[0].Message)
	}
	notes, _ := filepath.Glob(filepath.Join(filepath.Dir(snapDir), "recover", "*"))
	if len(notes) != 0 {
		t.Errorf("notes left: %v", notes)
	}
	if _, _, body := admin.do("GET", fmt.Sprintf("/runs/%d", failed2.ID), nil); strings.Contains(body, fmt.Sprintf(`action="/runs/%d/recover"`, failed2.ID)) {
		t.Error("a dismissed backup still offers the recovery")
	}
}
