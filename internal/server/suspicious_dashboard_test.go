package server_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// A suspicious backup nobody has reviewed is under Needs attention, so the
// banner does not say that everything is OK; a reviewed one is not.
func TestDashboardSuspicious(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	tid, _ := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := e.store.EnrollAgent(ctx, api.EnrollRequest{Token: token, Hostname: "pc1", OS: "linux", Arch: "amd64", Version: "test"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE agents SET last_seen_at=now()`); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	// Disabled too: the entry must not depend on the job running.
	job, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobFiles, AgentID: agents[0].ID, TargetID: tid, Name: "docs", Paths: []string{"/srv"}})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := e.pool.Exec(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, status, repo_url, started_at, finished_at, anomaly)
			VALUES ($1, $2, 'backup', 'manual', 'success', '', now(), now(), 'new data does not compress')`, agents[0].ID, job); err != nil {
			t.Fatal(err)
		}
	}
	const text = "suspicious backups to review: 2"
	_, _, body := admin.do("GET", "/", nil)
	if !strings.Contains(body, `class="health bad"`) || strings.Contains(body, "Everything is OK") || !strings.Contains(body, text) || !strings.Contains(body, fmt.Sprintf(`href="/jobs/%d"`, job)) {
		t.Error("an unreviewed suspicious backup does not make the dashboard red, or is not listed")
	}
	if _, err := e.pool.Exec(ctx, `UPDATE runs SET anomaly_ack=true`); err != nil {
		t.Fatal(err)
	}
	if _, _, body = admin.do("GET", "/", nil); strings.Contains(body, "suspicious backups to review:") {
		t.Error("a reviewed suspicious backup is still listed")
	}
}

// A suspicious backup whose job was deleted is reviewed on its own page:
// otherwise the dashboard stayed red for good.
func TestReviewBackupOfDeletedJob(t *testing.T) {
	x := newSourceEnv(t)
	job := x.job(t, server.Job{Kind: server.JobFiles, Name: "docs", Paths: []string{"/srv"}})
	run := x.done(t, job)
	page := fmt.Sprintf("/runs/%d", run)
	x.exec(t, `UPDATE runs SET anomaly='files changed', anomaly_ack=false WHERE id=$1`, run)
	if code, _, _ := x.admin.do("POST", page+"/reviewed", nil); code != 404 {
		t.Errorf("reviewed past the page of its job: %d", code)
	}
	x.exec(t, `DELETE FROM jobs WHERE id=$1`, job)
	if _, _, b := x.admin.do("GET", "/", nil); !strings.Contains(b, "suspicious backups to review: 1") || !strings.Contains(b, `href="`+page+`"`) {
		t.Error("not listed on the dashboard")
	}
	if _, _, b := x.admin.do("GET", page, nil); !strings.Contains(b, page+"/reviewed") || strings.Contains(b, "nil") {
		t.Error("the page of the run has no button, or a link to no job")
	}
	x.admin.do("POST", page+"/reviewed", nil)
	if _, _, b := x.admin.do("GET", "/", nil); strings.Contains(b, "suspicious backups to review:") {
		t.Error("still listed after the review")
	}
}

// Switching a job from "only warn" to "on" after a warning pauses retention:
// the flagged backup had counted as reviewed at once.
func TestSwitchingTheCheckOnPausesRetention(t *testing.T) {
	x := newSourceEnv(t)
	job := x.job(t, server.Job{Kind: server.JobFiles, Name: "docs", Paths: []string{"/srv"}})
	x.exec(t, `UPDATE jobs SET anomaly_mode='warn' WHERE id=$1`, job)
	for range 4 {
		x.checked(t, job, 180, 6, 0)
	}
	if x.checked(t, job, 180, 0, 170); x.held(job) {
		t.Fatal("a job that only warns paused its retention")
	}
	_, loc, _ := x.admin.do("POST", fmt.Sprintf("/jobs/%d/suspicious", job), url.Values{"before": {"warn"}, "mode": {""}})
	if !strings.Contains(unflash(loc), "retention is paused") || !x.held(job) {
		t.Fatalf("switched on: %s, paused %v", unflash(loc), x.held(job))
	}
	// Most files changed: no acceptance is offered, and a forged one has no effect.
	_, _, p := x.admin.do("GET", fmt.Sprintf("/jobs/%d", job), nil)
	m := reviewedField.FindStringSubmatch(p)
	if m == nil || strings.Contains(p, `name="accept_files"`) || !strings.Contains(p, "cannot be accepted as normal") {
		t.Fatal("the page offers to accept what looks like encryption")
	}
	x.admin.do("POST", fmt.Sprintf("/jobs/%d/release-hold", job), url.Values{"reviewed": {m[1]}, "accept_files": {"1"}, "reauth_password": {"admin-pass-123"}})
	if x.checked(t, job, 180, 0, 170); !x.held(job) {
		t.Error("the same encryption is not flagged the second time")
	}
}
