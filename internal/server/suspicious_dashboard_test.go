package server_test

import (
	"fmt"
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
