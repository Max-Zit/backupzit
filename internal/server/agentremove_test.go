package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/archiver"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/server"
	"github.com/max-zit/backupzit/internal/testutil"
)

// removeEnv is an agent with three backups of one job on S3 storage.
type removeEnv struct {
	e       *env
	admin   *client
	agentID int64
	host    string
	repoURL string
	call    func(method, p string, body, out any) int
}

func newRemoveEnv(t *testing.T, version string) *removeEnv {
	e := setup(t)
	ctx := e.ctx
	s3, err := testutil.StartS3Server("backups")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s3.Close)
	targetID, err := e.store.CreateTarget(ctx, server.Target{Name: "s3", Kind: "s3", URL: "s3://" + s3.Host + "/backups/files?tls=false", S3AccessKey: "AK", S3SecretKey: "SK"})
	if err != nil {
		t.Fatal(err)
	}
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	cfg, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, version)
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, p string, body, out any) int {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest(method, e.ts.URL+p, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+cfg.AgentUUID+":"+cfg.Secret)
		resp, err := e.ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if out != nil {
			json.NewDecoder(resp.Body).Decode(out)
		}
		return resp.StatusCode
	}
	call("POST", api.PathPoll, api.PollRequest{Hostname: "PC-17", OS: "Windows 11", Arch: "amd64", Version: version}, nil)
	agents, _ := e.store.ListAgents(ctx)
	a := agents[0]
	src := t.TempDir()
	jobID, err := e.store.CreateJob(ctx, server.Job{AgentID: a.ID, TargetID: targetID, Name: "Docs", Paths: []string{src}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	var repoURL string
	for i := 0; i < 3; i++ {
		os.WriteFile(filepath.Join(src, "f.txt"), []byte(fmt.Sprint("version ", i)), 0o644)
		runID, _ := e.store.QueueBackup(ctx, jobID, "manual")
		run, err := e.store.ClaimRun(ctx, a.ID)
		if err != nil || run == nil || run.ID != runID {
			t.Fatalf("claim: %+v %v", run, err)
		}
		repoURL = run.RepoURL
		be, err := backend.Open(ctx, run.RepoURL, backend.Options{S3AccessKey: "AK", S3SecretKey: "SK"})
		if err != nil {
			t.Fatal(err)
		}
		r, err := repo.Open(ctx, be, repo.Password(""))
		if err != nil {
			r, err = repo.Init(ctx, be, repo.Password(""))
		}
		if err != nil {
			t.Fatal(err)
		}
		sn, err := archiver.Run(ctx, r, archiver.Options{Paths: []string{src}, Tags: []string{fmt.Sprintf("job:%d", jobID)}})
		if err != nil {
			t.Fatal(err)
		}
		r.Close()
		if err := e.store.FinishRun(ctx, a.ID, runID, api.RunResult{Status: api.StatusSuccess, SnapshotID: sn.ID.String(), Stats: json.RawMessage(`{"files":10}`)}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	return &removeEnv{e: e, admin: admin, agentID: a.ID, host: a.Hostname, repoURL: repoURL, call: call}
}

// snapshots counts the backups in the agent's repository (-1: no repository).
func (x *removeEnv) snapshots(t *testing.T) int {
	ctx := context.Background()
	be, err := backend.Open(ctx, x.repoURL, backend.Options{S3AccessKey: "AK", S3SecretKey: "SK"})
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()
	r, err := repo.Open(ctx, be, repo.Password(""))
	if err != nil {
		return -1
	}
	defer r.Close()
	sns, err := r.ListSnapshots(ctx)
	if errors.Is(err, backend.ErrNotFound) {
		return -2 // a snapshot was deleted while listing: the clean-up is running
	}
	if err != nil {
		t.Fatal(err)
	}
	return len(sns)
}

// waitSnapshots waits for the background clean-up.
func (x *removeEnv) waitSnapshots(t *testing.T, want int) {
	for i := 0; i < 100; i++ {
		if x.snapshots(t) == want {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("backups: %d, want %d", x.snapshots(t), want)
}

func (x *removeEnv) agentExists() bool {
	_, err := x.e.store.GetAgent(x.e.ctx, x.agentID)
	return err == nil
}

func TestAgentRemoveKeepNewest(t *testing.T) {
	x := newRemoveEnv(t, "test")
	_, _, page := x.admin.do("GET", fmt.Sprintf("/agents/remove/%d", x.agentID), nil)
	for _, want := range []string{"Keep only the newest backup of each job", "Docs", ">3<", "cannot uninstall itself"} {
		if !strings.Contains(page, want) {
			t.Errorf("remove page lacks %q", want)
		}
	}
	if _, loc, _ := x.admin.do("POST", fmt.Sprintf("/agents/%d/delete", x.agentID), url.Values{"backups": {"last"}}); !strings.Contains(loc, "err=") || !x.agentExists() {
		t.Fatalf("deleted backups without the name typed: %s", loc)
	}
	if _, loc, _ := x.admin.do("POST", fmt.Sprintf("/agents/%d/delete", x.agentID), url.Values{"backups": {"last"}, "confirm": {x.host}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("remove: %s", loc)
	}
	if x.agentExists() {
		t.Fatal("agent not removed")
	}
	x.waitSnapshots(t, 1)
	// The result is logged when the whole clean-up has finished.
	var log []server.AuditEntry
	found := false
	for i := 0; i < 100 && !found; i++ {
		log, _ = x.e.store.ListAudit(x.e.ctx, 20)
		for _, a := range log {
			found = found || (a.Action == "agent.backups" && strings.Contains(a.Detail, "deleted 2 older backups"))
		}
		if !found {
			time.Sleep(100 * time.Millisecond)
		}
	}
	if !found {
		t.Errorf("audit log has no clean-up result: %+v", log)
	}
}

func TestAgentRemoveAllBackups(t *testing.T) {
	x := newRemoveEnv(t, "test")
	if _, loc, _ := x.admin.do("POST", fmt.Sprintf("/agents/%d/delete", x.agentID), url.Values{"backups": {"all"}, "confirm": {strings.ToLower(x.host)}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("remove: %s", loc)
	}
	x.waitSnapshots(t, -1)
}

func TestAgentRemoveKeepsBackupsByDefault(t *testing.T) {
	x := newRemoveEnv(t, "test")
	if _, loc, _ := x.admin.do("POST", fmt.Sprintf("/agents/%d/delete", x.agentID), url.Values{}); !strings.Contains(loc, "msg=") || x.agentExists() {
		t.Fatalf("remove: %s", loc)
	}
	time.Sleep(300 * time.Millisecond)
	if n := x.snapshots(t); n != 3 {
		t.Errorf("backups: %d, want 3", n)
	}
}

// An online agent uninstalls itself first and is removed when it reports.
func TestAgentRemoveUninstall(t *testing.T) {
	x := newRemoveEnv(t, "0.42.7")
	_, _, page := x.admin.do("GET", fmt.Sprintf("/agents/remove/%d", x.agentID), nil)
	if !strings.Contains(page, `name="uninstall" checked`) {
		t.Fatal("no uninstall option for an online agent")
	}
	if _, loc, _ := x.admin.do("POST", fmt.Sprintf("/agents/%d/delete", x.agentID), url.Values{"uninstall": {"on"}, "backups": {"last"}, "confirm": {x.host}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("remove: %s", loc)
	}
	if !x.agentExists() {
		t.Fatal("removed before it uninstalled")
	}
	var pr api.PollResponse
	x.call("POST", api.PathPoll, api.PollRequest{Hostname: "PC-17", OS: "Windows 11", Arch: "amd64", Version: "0.42.7"}, &pr)
	if pr.Run == nil || pr.Run.Kind != api.KindAgentUninstall {
		t.Fatalf("poll: %+v", pr.Run)
	}
	if c := x.call("POST", fmt.Sprintf("%s%d/finish", api.PathRunsPrefix, pr.Run.ID), api.RunResult{Status: api.StatusSuccess, Message: "uninstalling"}, nil); c != 200 {
		t.Fatalf("finish: %d", c)
	}
	if x.agentExists() {
		t.Fatal("agent not removed after uninstalling")
	}
	x.waitSnapshots(t, 1)
}

// A failed uninstall keeps the agent and its backups.
func TestAgentRemoveUninstallFails(t *testing.T) {
	x := newRemoveEnv(t, "0.42.7")
	x.admin.do("POST", fmt.Sprintf("/agents/%d/delete", x.agentID), url.Values{"uninstall": {"on"}, "backups": {"all"}, "confirm": {x.host}, "reauth_password": {"admin-pass-123"}})
	var pr api.PollResponse
	x.call("POST", api.PathPoll, api.PollRequest{Hostname: "PC-17", OS: "Windows 11", Arch: "amd64", Version: "0.42.7"}, &pr)
	if pr.Run == nil || pr.Run.Kind != api.KindAgentUninstall {
		t.Fatalf("poll: %+v", pr.Run)
	}
	x.call("POST", fmt.Sprintf("%s%d/finish", api.PathRunsPrefix, pr.Run.ID), api.RunResult{Status: api.StatusFailed, Message: "not installed from MSI"}, nil)
	if !x.agentExists() {
		t.Fatal("agent removed although the uninstall failed")
	}
	time.Sleep(300 * time.Millisecond)
	if n := x.snapshots(t); n != 3 {
		t.Errorf("backups: %d, want 3", n)
	}
	_, _, page := x.admin.do("GET", fmt.Sprintf("/agents/remove/%d", x.agentID), nil)
	if strings.Contains(page, "is uninstalling itself") {
		t.Error("still shown as uninstalling")
	}
}

// 0.72 review R2 observation: cancelling the queued uninstall ends the
// pending removal; the remove page no longer says it is uninstalling.
func TestAgentRemoveUninstallCancelled(t *testing.T) {
	x := newRemoveEnv(t, "0.42.7")
	x.admin.do("POST", fmt.Sprintf("/agents/%d/delete", x.agentID), url.Values{"uninstall": {"on"}, "backups": {"all"}, "confirm": {x.host}, "reauth_password": {"admin-pass-123"}})
	var runID int64
	if err := x.e.pool.QueryRow(x.e.ctx, `SELECT id FROM runs WHERE agent_id=$1 AND kind='agent-uninstall' AND status='queued'`, x.agentID).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	if _, loc, _ := x.admin.do("POST", fmt.Sprintf("/runs/%d/cancel", runID), url.Values{}); !strings.Contains(loc, "msg=") {
		t.Fatalf("cancel: %s", loc)
	}
	if !x.agentExists() {
		t.Fatal("agent removed")
	}
	_, _, page := x.admin.do("GET", fmt.Sprintf("/agents/remove/%d", x.agentID), nil)
	if strings.Contains(page, "is uninstalling itself") {
		t.Error("still shown as uninstalling after the cancel")
	}
}

// With four-eyes approval the choices wait with the request and are
// carried out when a second administrator approves.
func TestAgentRemoveFourEyes(t *testing.T) {
	x := newRemoveEnv(t, "test")
	const pw = "correct-horse-9"
	x.admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {"admin2"}, "role": {"admin"}, "password": {pw}, "password2": {pw}})
	if _, loc, _ := x.admin.do("POST", "/settings/four-eyes", url.Values{"four_eyes": {"on"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("four-eyes: %s", loc)
	}
	if _, loc, _ := x.admin.do("POST", fmt.Sprintf("/agents/%d/delete", x.agentID), url.Values{"backups": {"last"}, "confirm": {x.host}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "msg=Waiting") {
		t.Fatalf("not held: %s", loc)
	}
	if !x.agentExists() || x.snapshots(t) != 3 {
		t.Fatal("removed before approval")
	}
	var id int64
	x.e.pool.QueryRow(x.e.ctx, `SELECT id FROM approvals WHERE status='pending' ORDER BY id DESC LIMIT 1`).Scan(&id)
	admin2 := newClient(t, x.e)
	admin2.login("admin2", pw)
	if _, loc, _ := admin2.do("POST", fmt.Sprintf("/approvals/%d/approve", id), url.Values{"unconfirmed": {"1"}}); !strings.Contains(loc, "err=") || !x.agentExists() {
		t.Fatalf("approved without confirming the approver: %s", loc)
	}
	if _, loc, _ := admin2.do("POST", fmt.Sprintf("/approvals/%d/approve", id), url.Values{"reauth_password": {pw}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("approve: %s", loc)
	}
	if x.agentExists() {
		t.Fatal("agent not removed after approval")
	}
	x.waitSnapshots(t, 1)
}

// Kept backups of a removed agent stay in Activity, and the agent of the
// reinstalled computer (same name) takes them over and continues in the
// same repository.
func TestAgentRemoveKeepsHistoryAndAdopt(t *testing.T) {
	x := newRemoveEnv(t, "test")
	ctx := x.e.ctx
	old, _ := x.e.store.ListAgents(ctx)
	oldRepoDir := old[0].RepoDir
	oldJobs, _ := x.e.store.ListJobs(ctx)
	if len(oldJobs) == 0 {
		t.Fatal("no jobs to keep")
	}
	if _, loc, _ := x.admin.do("POST", fmt.Sprintf("/agents/%d/delete", x.agentID), url.Values{"backups": {"keep"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("remove: %s", loc)
	}
	if x.agentExists() {
		t.Fatal("removed agent still listed")
	}
	if code := x.call("POST", api.PathPoll, api.PollRequest{Hostname: "PC-17", Version: "test"}, nil); code != http.StatusUnauthorized {
		t.Errorf("removed agent may still sign in: %d", code)
	}
	if jobs, _ := x.e.store.ListJobs(ctx); len(jobs) != 0 {
		t.Errorf("jobs of the removed agent remain: %d", len(jobs))
	}
	_, _, page := x.admin.do("GET", fmt.Sprintf("/runs?agent=%d", x.agentID), nil)
	if strings.Count(page, ">removed<") < 3 || !strings.Contains(page, "Docs") {
		t.Errorf("Activity does not show the kept backups with their job")
	}
	_, _, page = x.admin.do("GET", "/agents", nil)
	if !strings.Contains(page, "Removed agents with kept backups") || strings.Contains(page, "Connect to the current agent") {
		t.Errorf("agents page: removed section or an early connect button")
	}
	if !strings.Contains(page, fmt.Sprintf("%d job", len(oldJobs))) {
		t.Error("the removed agent does not show its kept jobs") // #110
	}
	// An older console saved the jobs: they lack every column that came later,
	// and that must not cost a single one of them.
	if _, err := x.e.pool.Exec(ctx, `UPDATE agents SET removed_jobs=(SELECT jsonb_agg(e || jsonb_build_object('job', (e->'job') - 'anomaly_mode')) FROM jsonb_array_elements(removed_jobs) e) WHERE id=$1`, x.agentID); err != nil {
		t.Fatal(err)
	}
	// The computer gets the agent again.
	token, _, _ := x.e.store.CreateEnrollmentToken(ctx, time.Hour)
	cfg, err := agent.Enroll(ctx, x.e.ts.URL, token, x.e.fp, "test")
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("POST", x.e.ts.URL+api.PathPoll, strings.NewReader(`{"hostname":"PC-17","version":"test"}`))
	req.Header.Set("Authorization", "Bearer "+cfg.AgentUUID+":"+cfg.Secret)
	if resp, err := x.e.ts.Client().Do(req); err == nil {
		resp.Body.Close()
	}
	agents, _ := x.e.store.ListAgents(ctx)
	if len(agents) != 1 || agents[0].Hostname != x.host {
		t.Fatalf("new agent: %+v", agents)
	}
	newID := agents[0].ID
	_, _, page = x.admin.do("GET", "/agents", nil)
	if !strings.Contains(page, fmt.Sprintf(`action="/agents/%d/adopt"`, newID)) {
		t.Fatal("no connect button for the reinstalled computer")
	}
	_, loc, _ := x.admin.do("POST", fmt.Sprintf("/agents/%d/adopt", newID), url.Values{"removed": {fmt.Sprint(x.agentID)}})
	if !strings.Contains(loc, "msg=") {
		t.Fatalf("adopt: %s", loc)
	}
	// #110: its jobs are back, with their IDs, on the new agent, and the
	// old runs belong to them again.
	if !strings.Contains(unflash(loc), "Its jobs are back on this agent: "+oldJobs[0].Name) {
		t.Errorf("adopt message: %s", unflash(loc))
	}
	newJobs, _ := x.e.store.ListJobs(ctx)
	if len(newJobs) != len(oldJobs) || newJobs[0].ID != oldJobs[0].ID || newJobs[0].AgentID != newID || newJobs[0].Schedule != oldJobs[0].Schedule {
		t.Fatalf("jobs after connect: %+v", newJobs)
	}
	if rs, _ := x.e.store.ListRuns(ctx, server.RunFilter{JobID: oldJobs[0].ID}); len(rs) == 0 {
		t.Error("the runs of the job are not linked to it again")
	}
	a, _ := x.e.store.GetAgent(ctx, newID)
	if a.RepoDir != oldRepoDir {
		t.Errorf("repo dir %q, want the old %q", a.RepoDir, oldRepoDir)
	}
	runs, _ := x.e.store.ListRuns(ctx, server.RunFilter{AgentID: newID})
	if len(runs) < 3 || runs[0].AgentRemoved {
		t.Errorf("history not moved: %d runs", len(runs))
	}
	if _, _, page := x.admin.do("GET", "/agents", nil); strings.Contains(page, "Removed agents with kept backups") {
		t.Error("removed agent still listed after connecting")
	}
}

// U4, M-N13(a): an agent's backups are not deleted while retention of a job
// in its repositories is paused after a suspicious backup, or while a VM
// runs from a backup there (instant recovery), also not when a four-eyes
// approval is carried out later. Keeping them still works.
func TestAgentRemoveRefusedWhileHeldOrInstant(t *testing.T) {
	x := newRemoveEnv(t, "test")
	ctx := x.e.ctx
	remove := func(backups string) string {
		_, loc, _ := x.admin.do("POST", fmt.Sprintf("/agents/%d/delete", x.agentID), url.Values{"backups": {backups}, "confirm": {x.host}, "reauth_password": {"admin-pass-123"}})
		return loc
	}
	x.e.pool.Exec(ctx, `UPDATE jobs SET retention_hold=true WHERE agent_id=$1`, x.agentID)
	for _, b := range []string{"last", "all"} {
		if loc := remove(b); !strings.Contains(loc, "err=Retention+is+paused") || !x.agentExists() {
			t.Errorf("%s while retention is paused: %s", b, loc)
		}
	}
	x.e.pool.Exec(ctx, `UPDATE jobs SET retention_hold=false WHERE agent_id=$1`, x.agentID)

	var targetID int64
	var snap string
	x.e.pool.QueryRow(ctx, `SELECT target_id, snapshot_id FROM runs WHERE agent_id=$1 AND snapshot_id<>'' ORDER BY id DESC LIMIT 1`, x.agentID).Scan(&targetID, &snap)
	var instantID int64
	if err := x.e.pool.QueryRow(ctx, `INSERT INTO runs(agent_id, kind, trigger, repo_url, target_id, snapshot_id, status)
		VALUES($1,'vm-instant','manual',$2,$3,$4,'running') RETURNING id`, x.agentID, x.repoURL, targetID, snap).Scan(&instantID); err != nil {
		t.Fatal(err)
	}
	if loc := remove("all"); !strings.Contains(loc, "err=") || !strings.Contains(loc, "instant+recovery") || !x.agentExists() {
		t.Errorf("deleted while a VM runs from a backup: %s", loc)
	}
	x.e.pool.Exec(ctx, `UPDATE runs SET status='success', details='{"state":"discarded"}' WHERE id=$1`, instantID)

	// Four-eyes: retention is paused after the request, before the approval.
	const pw = "correct-horse-9"
	x.admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {"admin2"}, "role": {"admin"}, "password": {pw}, "password2": {pw}})
	if _, loc, _ := x.admin.do("POST", "/settings/four-eyes", url.Values{"four_eyes": {"on"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("four-eyes: %s", loc)
	}
	if loc := remove("last"); !strings.Contains(loc, "msg=Waiting") {
		t.Fatalf("not held: %s", loc)
	}
	x.e.pool.Exec(ctx, `UPDATE jobs SET retention_hold=true WHERE agent_id=$1`, x.agentID)
	var id int64
	x.e.pool.QueryRow(ctx, `SELECT id FROM approvals WHERE status='pending' ORDER BY id DESC LIMIT 1`).Scan(&id)
	admin2 := newClient(t, x.e)
	admin2.login("admin2", pw)
	if _, loc, _ := admin2.do("POST", fmt.Sprintf("/approvals/%d/approve", id), url.Values{"reauth_password": {pw}}); !strings.Contains(loc, "err=") || !x.agentExists() {
		t.Errorf("approved removal carried out while retention is paused: %s", loc)
	}
	time.Sleep(300 * time.Millisecond)
	if n := x.snapshots(t); n != 3 {
		t.Errorf("backups: %d, want 3", n)
	}
	// Keeping the backups is not refused (it waits for approval as before).
	if _, loc, _ := x.admin.do("POST", fmt.Sprintf("/agents/%d/delete", x.agentID), url.Values{"backups": {"keep"}}); !strings.Contains(loc, "msg=Waiting") {
		t.Errorf("remove and keep the backups: %s", loc)
	}
}

// An agent that uninstalls itself is removed when it reports; if a VM was
// started from one of its backups meanwhile, its backups are kept (U4).
func TestAgentRemoveUninstallKeepsBackupsOfInstantVM(t *testing.T) {
	x := newRemoveEnv(t, "0.42.7")
	ctx := x.e.ctx
	if _, loc, _ := x.admin.do("POST", fmt.Sprintf("/agents/%d/delete", x.agentID), url.Values{"uninstall": {"on"}, "backups": {"all"}, "confirm": {x.host}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("remove: %s", loc)
	}
	var pr api.PollResponse
	x.call("POST", api.PathPoll, api.PollRequest{Hostname: "PC-17", OS: "Windows 11", Arch: "amd64", Version: "0.42.7"}, &pr)
	if pr.Run == nil || pr.Run.Kind != api.KindAgentUninstall {
		t.Fatalf("poll: %+v", pr.Run)
	}
	// A VM of another node starts from a backup in its repository.
	token, _, _ := x.e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := agent.Enroll(ctx, x.e.ts.URL, token, x.e.fp, "test"); err != nil {
		t.Fatal(err)
	}
	var nodeID int64
	x.e.pool.QueryRow(ctx, `SELECT id FROM agents WHERE id<>$1 ORDER BY id DESC LIMIT 1`, x.agentID).Scan(&nodeID)
	if _, err := x.e.pool.Exec(ctx, `INSERT INTO runs(agent_id, kind, trigger, repo_url, target_id, snapshot_id, status)
		SELECT $1,'vm-instant','manual',repo_url,target_id,snapshot_id,'queued' FROM runs WHERE agent_id=$2 AND snapshot_id<>'' LIMIT 1`, nodeID, x.agentID); err != nil {
		t.Fatal(err)
	}
	if c := x.call("POST", fmt.Sprintf("%s%d/finish", api.PathRunsPrefix, pr.Run.ID), api.RunResult{Status: api.StatusSuccess, Message: "uninstalling"}, nil); c != 200 {
		t.Fatalf("finish: %d", c)
	}
	if x.agentExists() {
		t.Fatal("agent not removed after uninstalling")
	}
	time.Sleep(300 * time.Millisecond)
	if n := x.snapshots(t); n != 3 {
		t.Errorf("backups: %d, want 3", n)
	}
	found := false
	entries, _ := x.e.store.ListAudit(ctx, 20)
	for _, a := range entries {
		found = found || (a.Action == "agent.backups" && strings.Contains(a.Detail, "backups kept") && strings.Contains(a.Detail, "instant recovery"))
	}
	if !found {
		t.Errorf("the audit log does not say why the backups were kept: %+v", entries)
	}
	if runs, _ := x.e.store.ListRuns(ctx, server.RunFilter{AgentID: x.agentID}); len(runs) == 0 {
		t.Error("the kept backups are not in Activity")
	}
}

// HIGH 3(a): the parts further proxies of a vCenter connection back up are
// stored in the connection's repository too, under their own agent. When
// the connection's proxy is removed and its backups deleted, theirs go the
// same way: the removal page counts and names them, and their runs are
// marked as deleted with the repository ("delete all") or with the older
// backups of each part ("keep only the newest").
func TestAgentRemoveConnectionProxy(t *testing.T) {
	for _, mode := range []string{"last", "all"} {
		t.Run(mode, func(t *testing.T) { testRemoveConnectionProxy(t, mode) })
	}
}

func testRemoveConnectionProxy(t *testing.T, mode string) {
	e := setup(t)
	ctx := e.ctx
	s3, err := testutil.StartS3Server("backups")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s3.Close)
	opts := backend.Options{S3AccessKey: "AK", S3SecretKey: "SK"}
	targetID, err := e.store.CreateTarget(ctx, server.Target{Name: "s3", Kind: "s3", URL: "s3://" + s3.Host + "/backups/vms?tls=false", S3AccessKey: "AK", S3SecretKey: "SK"})
	if err != nil {
		t.Fatal(err)
	}
	enroll := func(host string) int64 {
		token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
		cfg, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test")
		if err != nil {
			t.Fatal(err)
		}
		var id int64
		if err := e.pool.QueryRow(ctx, `UPDATE agents SET hostname=$2 WHERE uuid=$1 RETURNING id`, cfg.AgentUUID, host).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	pa, pb := enroll("proxy-a"), enroll("proxy-b")
	hostID, err := e.store.CreateVMwareHost(ctx, server.VMwareHost{Name: "vc1", Address: "vc1.example", Username: "administrator@vsphere.local", Password: "x",
		ProxyAgentID: &pa, RepoDir: "esxi-vc1_0001", Version: "8.0.3", APIWrites: true})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobVM, AgentID: pa, TargetID: targetID, Name: "vc vms", Paths: []string{"*"}, Enabled: true, VMwareHostID: &hostID})
	if err != nil {
		t.Fatal(err)
	}
	repoURL := "s3://" + s3.Host + "/backups/vms/esxi-vc1_0001?tls=false"
	be, err := backend.Open(ctx, repoURL, opts)
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be, repo.Password(""))
	if err != nil {
		t.Fatal(err)
	}
	// Two starts, each with a part of each proxy: runs[agent] oldest first.
	runs := map[int64][]int64{}
	for i := 0; i < 2; i++ {
		for _, p := range []int64{pa, pb} {
			data, _, err := r.SaveBlob(ctx, repo.DataBlob, []byte(strings.Repeat(fmt.Sprintf("disk %d of %d ", i, p), 4000)))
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
			part := fmt.Sprintf("proxy:%d", p)
			sn := &repo.Snapshot{Time: time.Now(), Hostname: "vc1", Tree: tree, Tags: []string{fmt.Sprintf("job:%d", jobID), part}}
			if _, err := r.SaveSnapshot(ctx, sn); err != nil {
				t.Fatal(err)
			}
			var id int64
			if err := e.pool.QueryRow(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, repo_url, target_id, status, snapshot_id, vmware_host_id, part, finished_at)
				VALUES($1,$2,'vm-backup','manual',$3,$4,'success',$5,$6,$7,now()) RETURNING id`, p, jobID, repoURL, targetID, sn.ID.String(), hostID, part).Scan(&id); err != nil {
				t.Fatal(err)
			}
			runs[p] = append(runs[p], id)
			time.Sleep(10 * time.Millisecond)
		}
	}
	_ = r.Close()
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	_, _, page := admin.do("GET", fmt.Sprintf("/agents/remove/%d", pa), nil)
	page = html.UnescapeString(page)
	if !strings.Contains(page, "+2 restore points of other agents") || !strings.Contains(page, "proxy-b. Deleting backups here deletes theirs the same way") {
		t.Errorf("the removal page does not count or name the further proxy's restore points")
	}
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/agents/%d/delete", pa), url.Values{"backups": {mode}, "confirm": {"proxy-a"}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("remove: %s", loc)
	}
	var result string
	for deadline := time.Now().Add(30 * time.Second); result == "" && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		entries, _ := e.store.ListAudit(ctx, 20)
		for _, a := range entries {
			if a.Action == "agent.backups" {
				result = a.Detail
			}
		}
	}
	expired := func(id int64) bool {
		var x bool
		e.pool.QueryRow(ctx, `SELECT expired FROM runs WHERE id=$1`, id).Scan(&x)
		return x
	}
	switch mode {
	case "all":
		if !strings.Contains(result, "repository deleted") {
			t.Fatalf("result %q", result)
		}
		for _, id := range runs[pb] {
			if !expired(id) {
				t.Errorf("run %d of the further proxy is still a restore point after its repository was deleted", id)
			}
		}
	case "last":
		if !strings.Contains(result, "deleted 2 older backups") {
			t.Fatalf("result %q", result)
		}
		if !expired(runs[pb][0]) || expired(runs[pb][1]) || !expired(runs[pa][0]) || expired(runs[pa][1]) {
			t.Errorf("expired: proxy-a %v %v, proxy-b %v %v; want the older of each", expired(runs[pa][0]), expired(runs[pa][1]), expired(runs[pb][0]), expired(runs[pb][1]))
		}
	}
}

// With four eyes, the kept backups of an agent removed before are deleted
// once a second administrator approves (0.82, U9: it always failed).
func TestRemovedAgentsBackupsDeletedAfterApproval(t *testing.T) {
	x := newRemoveEnv(t, "test")
	const pw = "correct-horse-9"
	x.admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {"admin2"}, "role": {"admin"}, "password": {pw}, "password2": {pw}})
	if _, loc, _ := x.admin.do("POST", fmt.Sprintf("/agents/%d/delete", x.agentID), url.Values{"backups": {"keep"}}); !strings.Contains(loc, "msg=") || x.agentExists() {
		t.Fatalf("remove: %s", loc)
	}
	if _, loc, _ := x.admin.do("POST", "/settings/four-eyes", url.Values{"four_eyes": {"on"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("four-eyes: %s", loc)
	}
	if _, loc, _ := x.admin.do("POST", fmt.Sprintf("/agents/%d/delete", x.agentID), url.Values{"backups": {"last"}, "confirm": {x.host}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "msg=Waiting") {
		t.Fatalf("not held: %s", loc)
	}
	var id int64
	if err := x.e.pool.QueryRow(x.e.ctx, `SELECT id FROM approvals WHERE status='pending'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	admin2 := newClient(t, x.e)
	admin2.login("admin2", pw)
	if _, loc, _ := admin2.do("POST", fmt.Sprintf("/approvals/%d/approve", id), url.Values{"reauth_password": {pw}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("approve: %s", loc)
	}
	x.waitSnapshots(t, 1)
}
