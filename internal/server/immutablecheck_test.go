package server_test

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/runinfo"
	"github.com/max-zit/backupzit/internal/server"
	"github.com/max-zit/backupzit/internal/testutil"
)

// auditHas reports whether the audit log has an entry of action whose
// detail contains text.
func auditHas(t *testing.T, e *env, action, text string) bool {
	t.Helper()
	entries, err := e.store.ListAudit(e.ctx, 200)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range entries {
		if a.Action == action && strings.Contains(a.Detail, text) {
			return true
		}
	}
	return false
}

// short is a snapshot ID as a data check reports it.
func short(id string) string { return id[:api.CheckedSnapshotDigits] }

// #99: a data check of immutable storage (here S3 with Object Lock) that
// does not see backups the console keeps fails, names each one, shows under
// Needs attention and in the audit log; the backups can then be removed
// from the console. Expired backups, backups of a job with a run in
// progress, agents that do not list the snapshots and storage that is not
// immutable are not compared.
func TestDataCheckFindsBackupsMissingFromImmutableStorage(t *testing.T) {
	x := newVMPointsEnv(t)
	e, ctx := x.e, x.e.ctx
	if _, err := e.pool.Exec(ctx, `UPDATE storage_targets SET s3_lock_days=30 WHERE id=$1`, x.targetID); err != nil {
		t.Fatal(err)
	}
	// The oldest backup was removed by retention: not expected any more.
	if _, err := e.pool.Exec(ctx, `UPDATE runs SET expired=true WHERE id=$1::bigint`, x.runs[0]); err != nil {
		t.Fatal(err)
	}
	check := func(res api.RunResult) server.Run {
		t.Helper()
		id, err := e.store.QueueRepoCheck(ctx, x.jobID, "manual")
		if err != nil {
			t.Fatal(err)
		}
		if run, err := e.store.ClaimRun(ctx, x.agentID); err != nil || run == nil || run.ID != id {
			t.Fatalf("claim the check: %+v %v", run, err)
		}
		if err := e.store.FinishRun(ctx, x.agentID, id, res); err != nil {
			t.Fatal(err)
		}
		run, _ := e.store.GetRun(ctx, id)
		return run
	}
	ok := api.RunResult{Status: api.StatusSuccess, Message: "Checked 1 backups: no errors"}

	// An agent before 0.64 lists nothing: no comparison.
	if run := check(ok); run.Status != api.StatusSuccess || len(run.Details) != 0 {
		t.Fatalf("old agent: %s %s", run.Status, run.Details)
	}

	// The newest backup is there, the middle one is not.
	res := ok
	res.SnapshotsListed, res.CheckedSnapshots = true, []string{short(x.snaps[2])}
	run := check(res)
	if run.Status != api.StatusFailed || !strings.Contains(run.Message, "1 backup is missing from the immutable storage") || !strings.Contains(run.Message, "no errors") {
		t.Fatalf("check: %s %q", run.Status, run.Message)
	}
	want := fmt.Sprintf("snapshot %s of pve1, backup of ", x.snaps[1][:8])
	if len(run.Errors) != 1 || !strings.Contains(run.Errors[0], want) || !strings.Contains(run.Errors[0], fmt.Sprintf("(run %s), is missing from the storage", x.runs[1])) {
		t.Fatalf("errors: %q", run.Errors)
	}
	if !auditHas(t, e, "storage.snapshots_missing", fmt.Sprintf("data check %d", run.ID)) {
		t.Error("no audit entry")
	}
	var hold bool
	e.pool.QueryRow(ctx, `SELECT retention_hold FROM jobs WHERE id=$1`, x.jobID).Scan(&hold)
	if hold {
		t.Error("retention was paused")
	}
	_, _, page := x.admin.do("GET", "/", nil)
	if !strings.Contains(page, "backups missing from the immutable storage: 1 (data check)") {
		t.Error("not under Needs attention")
	}
	_, _, page = x.admin.do("GET", fmt.Sprintf("/runs/%d", run.ID), nil)
	if !strings.Contains(page, "Remove the missing backups from the console") {
		t.Error("the run page does not offer to remove the missing backups")
	}
	missingCheck := run.ID

	// A backup of the job is running: its retention may have removed one
	// that the console has not heard of yet, so the job is left out.
	rid, _ := e.store.QueueBackup(ctx, x.jobID, "manual")
	if r, err := e.store.ClaimRun(ctx, x.agentID); err != nil || r == nil || r.ID != rid {
		t.Fatalf("claim the backup: %+v %v", r, err)
	}
	busy := ok
	busy.SnapshotsListed = true
	id, err := e.store.QueueRepoCheck(ctx, x.jobID, "manual")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.ClaimRun(ctx, x.agentID); err != nil {
		t.Fatal(err)
	}
	if err := e.store.FinishRun(ctx, x.agentID, id, busy); err != nil {
		t.Fatal(err)
	}
	if run, _ := e.store.GetRun(ctx, id); run.Status != api.StatusSuccess {
		t.Errorf("a check while a backup runs: %s %q", run.Status, run.Message)
	}
	e.store.FinishRun(ctx, x.agentID, rid, api.RunResult{Status: api.StatusFailed, Message: "test"})

	// Removed from the console after a review: later checks are clean.
	_, loc, _ := x.admin.do("POST", fmt.Sprintf("/runs/%d/forget-missing", missingCheck), url.Values{"reauth_password": {"admin-pass-123"}})
	if !strings.Contains(loc, "msg=") {
		msg, _ := url.QueryUnescape(loc)
		t.Fatalf("forget: %s", msg)
	}
	if !x.expired(x.runs[1]) || x.expired(x.runs[2]) {
		t.Errorf("expired after the removal: %v %v", x.expired(x.runs[1]), x.expired(x.runs[2]))
	}
	if !auditHas(t, e, "storage.snapshots_missing_removed", "1 restore points") {
		t.Error("no audit entry for the removal")
	}
	if run := check(res); run.Status != api.StatusSuccess {
		t.Errorf("after the removal: %s %q", run.Status, run.Errors)
	}
	if _, _, page := x.admin.do("GET", "/", nil); strings.Contains(page, "backups missing from the immutable storage") {
		t.Error("still under Needs attention")
	}

	// Storage that is not immutable: a folder cleaned up by hand is no alarm.
	if _, err := e.pool.Exec(ctx, `UPDATE storage_targets SET s3_lock_days=0 WHERE id=$1`, x.targetID); err != nil {
		t.Fatal(err)
	}
	none := ok
	none.SnapshotsListed = true
	if run := check(none); run.Status != api.StatusSuccess || len(run.Details) != 0 {
		t.Errorf("not immutable: %s %s", run.Status, run.Details)
	}
}

// hardenedVault is a console with a hardened repository target and one
// agent (version "test", so it reports what a data check saw).
type hardenedVault struct {
	e        *env
	hr       *testutil.HardenedServer
	root     string // where the hardened repository keeps its files
	targetID int64
	agentID  int64
	ag       *agent.Agent
	admin    *client
}

func newHardenedVault(t *testing.T) *hardenedVault {
	t.Helper()
	e := setup(t)
	v := &hardenedVault{e: e, root: filepath.Join(t.TempDir(), "vault")}
	var err error
	if v.hr, err = testutil.StartHardened(v.root, 7); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(v.hr.Close)
	v.targetID, err = e.store.CreateTarget(e.ctx, server.Target{Name: "vault", Kind: "hardened", URL: "hardened://" + v.hr.Host + "/office",
		HardenedKey: v.hr.Key, HardenedFingerprint: v.hr.Fingerprint})
	if err != nil {
		t.Fatal(err)
	}
	token, _, _ := e.store.CreateEnrollmentToken(e.ctx, time.Hour)
	cfg, err := agent.Enroll(e.ctx, e.ts.URL, token, e.fp, "test")
	if err != nil {
		t.Fatal(err)
	}
	v.ag = agent.New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), "test")
	v.ag.VSS = false
	agents, _ := e.store.ListAgents(e.ctx)
	v.agentID = agents[0].ID
	v.admin = newClient(t, e)
	v.admin.login("admin", "admin-pass-123")
	return v
}

// dir is where the hardened repository keeps the files of repository u.
func (v *hardenedVault) dir(u string) string {
	return filepath.Join(v.root, filepath.FromSlash(strings.TrimPrefix(u, "hardened://"+v.hr.Host+"/")))
}

// #99 end to end: a snapshot file removed on the hardened repository's
// server (by someone with root there) is found by the next data check of
// a 0.64 agent.
func TestDataCheckOfHardenedRepositoryFindsRemovedSnapshot(t *testing.T) {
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
	checkNow := func() server.Run {
		t.Helper()
		id, err := e.store.QueueRepoCheck(ctx, jobID, "manual")
		if err != nil {
			t.Fatal(err)
		}
		runAgent(t, v.ag)
		run, _ := e.store.GetRun(ctx, id)
		return run
	}
	if run := checkNow(); run.Status != api.StatusSuccess {
		t.Fatalf("check of a complete repository: %s %q %v", run.Status, run.Message, run.Errors)
	}
	if err := os.Remove(filepath.Join(v.dir(runs[0].RepoURL), "snapshots", runs[0].SnapshotID)); err != nil {
		t.Fatal(err)
	}
	run := checkNow()
	if run.Status != api.StatusFailed || len(run.Errors) == 0 || !strings.Contains(run.Errors[0], fmt.Sprintf("snapshot %s of ", runs[0].SnapshotID[:8])) ||
		!strings.Contains(run.Errors[0], fmt.Sprintf("(run %d), is missing from the storage", runs[0].ID)) {
		t.Fatalf("check after the removal: %s %q %q", run.Status, run.Message, run.Errors)
	}
	for _, l := range run.Errors {
		if strings.Contains(l, runs[1].SnapshotID[:8]) {
			t.Errorf("the backup that is there is reported: %q", l)
		}
	}
}

// #99 with K of 0.63: a repository that vanished from immutable storage is
// an alarm when its restore points are to be deleted, not a clean-up: they
// stay, and the audit log and the console log say so.
func TestStorageVMsDeleteVanishedImmutableRepository(t *testing.T) {
	v := newHardenedVault(t)
	e, ctx := v.e, v.e.ctx
	logs := &logBuffer{}
	e.srv.SetLog(slog.New(slog.NewTextHandler(logs, nil)))
	inv := `{"platform":"proxmox","node":"pve1","guests":[{"vmid":101,"name":"web","type":"qemu","node":"pve1"}],"storage":["local"]}`
	if err := e.store.TouchAgent(ctx, v.agentID, api.PollRequest{Hostname: "pve1", OS: "Proxmox VE 8", Hypervisor: json.RawMessage(inv)}, ""); err != nil {
		t.Fatal(err)
	}
	jobID, err := e.store.CreateJob(ctx, server.Job{AgentID: v.agentID, TargetID: v.targetID, Name: "web vm", Kind: server.JobVM, Paths: []string{"101"}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	runID, _ := e.store.QueueBackup(ctx, jobID, "manual")
	run, err := e.store.ClaimRun(ctx, v.agentID)
	if err != nil || run == nil || run.ID != runID {
		t.Fatalf("claim: %+v %v", run, err)
	}
	be, err := backend.Open(ctx, run.RepoURL, backend.Options{HardenedKey: v.hr.Key, HardenedFingerprint: v.hr.Fingerprint})
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be, repo.Password(""))
	if err != nil {
		t.Fatal(err)
	}
	data, _, err := r.SaveBlob(ctx, repo.DataBlob, []byte(strings.Repeat("disk ", 4000)))
	if err != nil {
		t.Fatal(err)
	}
	tree, err := r.SaveTree(ctx, &repo.Tree{Nodes: []repo.Node{{Name: "disk", Type: repo.NodeFile, Size: 1, Content: []repo.ID{data}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	sn := &repo.Snapshot{Time: time.Now(), Hostname: "pve1", Tree: tree, Guests: []repo.Guest{{Platform: "proxmox", Type: "qemu", VMID: 101, Name: "web"}},
		Tags: []string{fmt.Sprintf("job:%d", jobID)}}
	if _, err := r.SaveSnapshot(ctx, sn); err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	if err := e.store.FinishRun(ctx, v.agentID, runID, api.RunResult{Status: api.StatusSuccess, SnapshotID: sn.ID.String(), Details: runinfo.Guests(sn)}); err != nil {
		t.Fatal(err)
	}
	// Someone with root on the hardened server removes the repository.
	if err := os.RemoveAll(v.dir(run.RepoURL)); err != nil {
		t.Fatal(err)
	}
	_, loc, _ := v.admin.do("POST", fmt.Sprintf("/targets/%d/vms/delete", v.targetID), url.Values{"run": {fmt.Sprint(runID)}, "reauth_password": {"admin-pass-123"}})
	if u, _ := url.Parse(loc); u.Query().Get("msg") == "" {
		t.Fatalf("delete: %s", loc)
	}
	x := &vmPointsEnv{e: e}
	if res := x.vmBackupsResult(t, 0); !strings.Contains(res, "no longer on the immutable storage") || !strings.Contains(res, "The restore points stay") {
		t.Errorf("result %q", res)
	}
	if x.expired(fmt.Sprint(runID)) {
		t.Error("the restore point was removed from the console")
	}
	if !auditHas(t, e, "storage.repository_missing", run.RepoURL) {
		t.Error("no alarm in the audit log")
	}
	if l := logs.String(); !strings.Contains(l, "level=ERROR") || !strings.Contains(l, "repository missing from immutable storage") {
		t.Errorf("log: %s", l)
	}
}
