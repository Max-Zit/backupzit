package server_test

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

func TestAPIMore(t *testing.T) {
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
	ag.LogPath = filepath.Join(t.TempDir(), "agent.log")
	os.WriteFile(ag.LogPath, []byte("time=x level=INFO msg=\"hello from the agent\"\n"), 0o600)
	agents, _ := e.store.ListAgents(ctx)
	tid, _ := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: filepath.Join(t.TempDir(), "nas")})
	src := t.TempDir()
	os.WriteFile(filepath.Join(src, "a.txt"), []byte("a"), 0o644)
	jobID, _ := e.store.CreateJob(ctx, server.Job{AgentID: agents[0].ID, TargetID: tid, Name: "docs \"main\"", Paths: []string{src}, Enabled: true})
	e.store.QueueBackup(ctx, jobID, "manual")
	runAgent(t, ag)

	view := apiToken(t, admin, "viewer")
	op := apiToken(t, admin, "operator")
	if code, body := apiCall(t, e, view, "GET", fmt.Sprintf("/api/v1/agents/%d", agents[0].ID)); code != 200 || !strings.Contains(body, `"online":true`) {
		t.Errorf("agent: %d %s", code, body)
	}
	if code, _ := apiCall(t, e, view, "POST", fmt.Sprintf("/api/v1/jobs/%d/disable", jobID)); code != 403 {
		t.Errorf("viewer disabled a job: %d", code)
	}
	if code, body := apiCall(t, e, op, "POST", fmt.Sprintf("/api/v1/jobs/%d/disable", jobID)); code != 202 || !strings.Contains(body, `"enabled":false`) {
		t.Errorf("disable: %d %s", code, body)
	}
	if j, _ := e.store.GetJob(ctx, jobID); j.Enabled {
		t.Error("job still enabled")
	}
	apiCall(t, e, op, "POST", fmt.Sprintf("/api/v1/jobs/%d/enable", jobID))
	if j, _ := e.store.GetJob(ctx, jobID); !j.Enabled {
		t.Error("job not enabled again")
	}
	if code, body := apiCall(t, e, view, "GET", "/api/v1/storage"); code != 200 || !strings.Contains(body, `"name":"nas"`) {
		t.Errorf("storage: %d %s", code, body)
	}

	// Metrics in the Prometheus text format.
	code, body := apiCall(t, e, view, "GET", "/api/v1/metrics")
	if code != 200 || !strings.Contains(body, `backupzit_agents{state="online"} 1`) ||
		!strings.Contains(body, fmt.Sprintf(`backupzit_job_last_status{job_id="%d",job="docs \"main\"",kind="files",agent=`, jobID)) ||
		!strings.Contains(body, "backupzit_job_last_success_timestamp_seconds{") || strings.Contains(body, "null") {
		t.Errorf("metrics: %d\n%s", code, body)
	}
	if code, _ := apiCall(t, e, "bzt_wrong", "GET", "/api/v1/metrics"); code != 401 {
		t.Errorf("metrics without a valid token: %d", code)
	}

	// The agent's log over the API.
	code, body = apiCall(t, e, op, "POST", fmt.Sprintf("/api/v1/agents/%d/log", agents[0].ID))
	var res struct {
		RunID int64 `json:"run_id"`
	}
	json.Unmarshal([]byte(body), &res)
	if code != 202 || res.RunID == 0 {
		t.Fatalf("request log: %d %s", code, body)
	}
	if code, _ := apiCall(t, e, op, "GET", fmt.Sprintf("/api/v1/runs/%d/log", res.RunID)); code != 404 {
		t.Errorf("log before the agent sent it: %d", code)
	}
	runAgent(t, ag)
	if code, body := apiCall(t, e, op, "GET", fmt.Sprintf("/api/v1/runs/%d/log", res.RunID)); code != 200 || !strings.Contains(body, "hello from the agent") {
		t.Errorf("log: %d %.300s", code, body)
	}
}

// TestAPIRetentionPaused: a job whose retention is paused after a
// suspicious backup says so over the API (a copy job of it too), and so do
// its later backups, which the console sent without a retention rule.
func TestAPIRetentionPaused(t *testing.T) {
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
	tid, _ := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: filepath.Join(t.TempDir(), "nas")})
	src := t.TempDir()
	os.WriteFile(filepath.Join(src, "a.txt"), []byte("a"), 0o644)
	jobID, _ := e.store.CreateJob(ctx, server.Job{AgentID: agents[0].ID, TargetID: tid, Name: "docs", Paths: []string{src}, Enabled: true})
	view := apiToken(t, admin, "viewer")
	const hint = "Retention paused after a suspicious backup"

	before, _ := e.store.QueueBackup(ctx, jobID, "manual")
	runAgent(t, ag)
	if code, body := apiCall(t, e, view, "GET", fmt.Sprintf("/api/v1/jobs/%d", jobID)); code != 200 || !strings.Contains(body, `"retention_paused":false`) {
		t.Errorf("job before the pause: %d %s", code, body)
	}

	e.pool.Exec(ctx, `UPDATE jobs SET retention_hold=true WHERE id=$1`, jobID)
	held, _ := e.store.QueueBackup(ctx, jobID, "manual")
	runAgent(t, ag)
	if code, body := apiCall(t, e, view, "GET", fmt.Sprintf("/api/v1/jobs/%d", jobID)); code != 200 || !strings.Contains(body, `"retention_paused":true`) {
		t.Errorf("job while paused: %d %s", code, body)
	}
	if code, body := apiCall(t, e, view, "GET", "/api/v1/jobs"); code != 200 || !strings.Contains(body, `"retention_paused":true`) {
		t.Errorf("job list while paused: %d %s", code, body)
	}
	if code, body := apiCall(t, e, view, "GET", fmt.Sprintf("/api/v1/runs/%d", held)); code != 200 || !strings.Contains(body, hint) || !strings.Contains(body, `"status":"success"`) {
		t.Errorf("backup while paused: %d %s", code, body)
	}
	if code, body := apiCall(t, e, view, "GET", fmt.Sprintf("/api/v1/runs/%d", before)); code != 200 || strings.Contains(body, hint) {
		t.Errorf("backup before the pause: %d %s", code, body)
	}

	// A copy job of the paused job removes nothing either.
	tid2, _ := e.store.CreateTarget(ctx, server.Target{Name: "usb", Kind: "local", URL: filepath.Join(t.TempDir(), "usb")})
	copyID, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobCopy, AgentID: agents[0].ID, TargetID: tid2, Name: "docs copy", SourceJobID: &jobID, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if code, body := apiCall(t, e, view, "GET", fmt.Sprintf("/api/v1/jobs/%d", copyID)); code != 200 || !strings.Contains(body, `"retention_paused":true`) {
		t.Errorf("copy job of a paused job: %d %s", code, body)
	}
	if _, body := apiCall(t, e, view, "GET", "/api/v1/jobs"); strings.Count(body, `"retention_paused":true`) != 2 {
		t.Errorf("job list: %s", body)
	}

	// A run that still removed backups (its rule was sent before the pause)
	// and a failed run get no note.
	finish := func(res api.RunResult) string {
		t.Helper()
		rid, _ := e.store.QueueBackup(ctx, jobID, "manual")
		if r, err := e.store.ClaimRun(ctx, agents[0].ID); err != nil || r == nil || r.ID != rid {
			t.Fatalf("claim: %v %v", r, err)
		}
		if err := e.store.FinishRun(ctx, agents[0].ID, rid, res); err != nil {
			t.Fatal(err)
		}
		_, body := apiCall(t, e, view, "GET", fmt.Sprintf("/api/v1/runs/%d", rid))
		return body
	}
	if body := finish(api.RunResult{Status: api.StatusSuccess, Message: "done", SnapshotID: strings.Repeat("ab", 32), Forgotten: []string{strings.Repeat("cd", 32)}}); strings.Contains(body, hint) {
		t.Errorf("run that removed a backup: %s", body)
	}
	if body := finish(api.RunResult{Status: api.StatusFailed, Message: "disk full"}); strings.Contains(body, hint) {
		t.Errorf("failed run: %s", body)
	}
	if body := finish(api.RunResult{Status: api.StatusWarning, Message: "2 files skipped", SnapshotID: strings.Repeat("ef", 32)}); !strings.Contains(body, "2 files skipped — "+hint) {
		t.Errorf("run with warnings: %s", body)
	}

	// After retention is resumed, the job and its backups look normal again.
	e.pool.Exec(ctx, `UPDATE jobs SET retention_hold=false WHERE id=$1`, jobID)
	if body := finish(api.RunResult{Status: api.StatusSuccess, Message: "done", SnapshotID: strings.Repeat("12", 32)}); strings.Contains(body, hint) {
		t.Errorf("run after the pause: %s", body)
	}
	if _, body := apiCall(t, e, view, "GET", "/api/v1/jobs"); strings.Contains(body, `"retention_paused":true`) {
		t.Errorf("job list after the pause: %s", body)
	}
}

// TestAPIJobCheck: a data check of a job's storage can be started over the
// API as in the console (POST /jobs/{id}/check), for scripts that run one
// every month.
func TestAPIJobCheck(t *testing.T) {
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
	tid, _ := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: filepath.Join(t.TempDir(), "nas")})
	src := t.TempDir()
	os.WriteFile(filepath.Join(src, "a.txt"), []byte(strings.Repeat("backup data ", 5000)), 0o644)
	jobID, _ := e.store.CreateJob(ctx, server.Job{AgentID: agents[0].ID, TargetID: tid, Name: "docs", Paths: []string{src}, Enabled: true})
	view := apiToken(t, admin, "viewer")
	rest := apiToken(t, admin, "restore")
	path := fmt.Sprintf("/api/v1/jobs/%d/check", jobID)

	if code, body := apiCall(t, e, rest, "POST", path); code != 409 || !strings.Contains(body, "no backup to check yet") {
		t.Errorf("check without a backup: %d %s", code, body)
	}
	e.store.QueueBackup(ctx, jobID, "manual")
	runAgent(t, ag)

	if code, _ := apiCall(t, e, view, "POST", path); code != 403 {
		t.Errorf("viewer started a check: %d", code)
	}
	if code, _ := apiCall(t, e, rest, "POST", "/api/v1/jobs/999/check"); code != 404 {
		t.Errorf("check of a missing job: %d", code)
	}
	code, body := apiCall(t, e, rest, "POST", path)
	var res struct {
		RunID int64 `json:"run_id"`
	}
	json.Unmarshal([]byte(body), &res)
	if code != 202 || res.RunID == 0 {
		t.Fatalf("check: %d %s", code, body)
	}
	if code, body := apiCall(t, e, rest, "POST", path); code != 409 || !strings.Contains(body, "already queued") {
		t.Errorf("second check while one is queued: %d %s", code, body)
	}
	entries, _ := e.store.ListAudit(ctx, 20)
	audited := false
	for _, x := range entries {
		audited = audited || (x.Action == "api.job_check" && strings.Contains(x.Detail, fmt.Sprintf("job %d, run %d", jobID, res.RunID)))
	}
	if !audited {
		t.Error("check not in the audit log")
	}
	runAgent(t, ag)
	if code, body := apiCall(t, e, view, "GET", fmt.Sprintf("/api/v1/runs/%d", res.RunID)); code != 200 ||
		!strings.Contains(body, `"kind":"repo-check"`) || !strings.Contains(body, `"trigger":"api"`) || !strings.Contains(body, `"status":"success"`) {
		t.Errorf("check run: %d %.400s", code, body)
	}

	// The same roles may start it as Check data on the job page: restore
	// operator and up.
	for _, role := range []string{"viewer", "restore", "operator", "admin"} {
		name := "check-" + role
		if _, err := e.store.CreateUser(ctx, server.User{Username: name, DisplayName: name, Role: role}, "check-password-1"); err != nil {
			t.Fatal(err)
		}
		c := newClient(t, e)
		if !c.login(name, "check-password-1") {
			t.Fatalf("%s login", role)
		}
		page, _, _ := c.do("POST", fmt.Sprintf("/jobs/%d/check", jobID), url.Values{})
		code, body := apiCall(t, e, apiToken(t, c, role), "POST", path)
		if ui, viaAPI := page != http.StatusForbidden, code != http.StatusForbidden; ui != viaAPI || ui != (role != "viewer") {
			t.Errorf("%s: job page %d, API %d %s", role, page, code, body)
		}
	}
}

// TestAPIRunsFilter: status filters in the database before the limit, a
// limit above 1000 returns 1000, and wrong values are refused (F10).
func TestAPIRunsFilter(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := e.store.EnrollAgent(ctx, api.EnrollRequest{Token: token, Hostname: "pc1", OS: "linux", Arch: "amd64", Version: "test"}); err != nil {
		t.Fatal(err)
	}
	// 3 old failed runs, then 1100 newer successful ones.
	if _, err := e.pool.Exec(ctx, `INSERT INTO runs(agent_id, kind, trigger, status, repo_url, queued_at)
		SELECT a.id, 'backup', 'manual', CASE WHEN g <= 3 THEN 'failed' ELSE 'success' END, '', now() - interval '1 day' + g * interval '1 second'
		FROM agents a, generate_series(1, 1103) g`); err != nil {
		t.Fatal(err)
	}
	view := apiToken(t, admin, "viewer")
	count := func(path string) int {
		code, body := apiCall(t, e, view, "GET", path)
		if code != 200 {
			t.Fatalf("%s: %d %s", path, code, body)
		}
		var list []map[string]any
		if err := json.Unmarshal([]byte(body), &list); err != nil {
			t.Fatal(err)
		}
		return len(list)
	}
	if n := count("/api/v1/runs?status=failed&limit=20"); n != 3 {
		t.Errorf("failed runs behind 1100 newer ones: %d, want 3", n)
	}
	if n := count("/api/v1/runs?limit=5000"); n != 1000 {
		t.Errorf("limit 5000: %d runs, want 1000", n)
	}
	if n := count("/api/v1/runs"); n != 100 {
		t.Errorf("default limit: %d runs, want 100", n)
	}
	for _, q := range []string{"limit=0", "limit=abc", "status=done"} {
		if code, body := apiCall(t, e, view, "GET", "/api/v1/runs?"+q); code != 400 {
			t.Errorf("%s: %d %s, want 400", q, code, body)
		}
	}
}
