package server_test

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// TestDashboardHealthBanner (#174): one banner on top says whether all is
// well or how many entries of Needs attention there are; the tiles come in
// the groups Protection, Activity and Security.
func TestDashboardHealthBanner(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	_, _, body := admin.do("GET", "/", nil)
	if !strings.Contains(body, `class="health ok"`) || !strings.Contains(body, "Everything is OK") || strings.Contains(body, `id="attention"`) {
		t.Errorf("empty console: no OK banner or an attention list")
	}
	for _, g := range []string{`id="sg-protection"`, `id="sg-activity"`, `id="sg-security"`} {
		if !strings.Contains(body, g) {
			t.Errorf("tile group %s missing", g)
		}
	}

	tid, _ := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := e.store.EnrollAgent(ctx, api.EnrollRequest{Token: token, Hostname: "pc1", OS: "linux", Arch: "amd64", Version: "test"}); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	job, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobFiles, AgentID: agents[0].ID, TargetID: tid, Name: "docs", Paths: []string{"/srv"}, Enabled: true,
		Options: server.JobOptions{RPOHours: 24}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, status, repo_url, started_at, finished_at, message)
		VALUES ($1, $2, 'backup', 'manual', 'failed', '', now(), now(), 'disk full')`, agents[0].ID, job); err != nil {
		t.Fatal(err)
	}
	// Created two days ago: no good backup within the 24 h RPO.
	if _, err := e.pool.Exec(ctx, `UPDATE jobs SET created_at = now() - interval '2 days' WHERE id=$1`, job); err != nil {
		t.Fatal(err)
	}
	_, _, body = admin.do("GET", "/", nil)
	if !strings.Contains(body, `class="health bad"`) || !regexp.MustCompile(`\d+ items? needs? attention`).MatchString(body) ||
		!strings.Contains(body, `href="#attention"`) || !strings.Contains(body, `id="attention"`) {
		t.Errorf("failed job: no red banner pointing at the list")
	}
	if !strings.Contains(body, "jobs with a successful backup within their RPO") || !strings.Contains(body, "missed their RPO: 1") {
		t.Error("RPO tile does not say what it counts")
	}
}
