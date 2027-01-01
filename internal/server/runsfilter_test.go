package server_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// TestActivityFilters (#171): the Activity page filters by status, job,
// agent, run type and dates, pages 100 runs at a time, the job page links
// to its older runs and the dashboard hides agent updates by default.
func TestActivityFilters(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	tid, err := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	for _, h := range []string{"pc1", "pc2"} {
		if _, err := e.store.EnrollAgent(ctx, api.EnrollRequest{Token: token, Hostname: h, OS: "linux", Arch: "amd64", Version: "test"}); err != nil {
			t.Fatal(err)
		}
	}
	agents, _ := e.store.ListAgents(ctx)
	a1, a2 := agents[0], agents[1]
	if a1.Hostname != "pc1" {
		a1, a2 = a2, a1
	}
	job, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobFiles, AgentID: a1.ID, TargetID: tid, Name: "docs", Paths: []string{"/srv"}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	ins := func(agent int64, jobID any, kind, status string, at time.Time) {
		t.Helper()
		if _, err := e.pool.Exec(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, status, repo_url, queued_at, started_at, finished_at)
			VALUES ($1, $2, $3, 'manual', $4, '', $5, $5, $5)`, agent, jobID, kind, status, at); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	// 120 backups of the job over the last days, one of them failed.
	for i := range 120 {
		st := "success"
		if i == 5 {
			st = "failed"
		}
		ins(a1.ID, job, "backup", st, now.Add(-time.Duration(i)*time.Hour))
	}
	ins(a2.ID, nil, "agent-update", "success", now.Add(time.Minute))
	ins(a2.ID, nil, "restore", "warning", now.Add(-30*24*time.Hour))

	list := func(f server.RunFilter) []server.Run {
		t.Helper()
		runs, err := e.store.ListRuns(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		return runs
	}
	if n := len(list(server.RunFilter{Limit: 1000})); n != 122 {
		t.Errorf("all: %d", n)
	}
	if r := list(server.RunFilter{Status: "failed", Limit: 1000}); len(r) != 1 || r[0].Kind != "backup" {
		t.Errorf("failed: %v", r)
	}
	if r := list(server.RunFilter{Kinds: []string{"restore", "vm-restore"}, Limit: 1000}); len(r) != 1 || r[0].Kind != "restore" {
		t.Errorf("restores: %v", r)
	}
	if r := list(server.RunFilter{ExcludeKinds: []string{"agent-update"}, Limit: 1000}); len(r) != 121 {
		t.Errorf("without updates: %d", len(r))
	}
	if r := list(server.RunFilter{AgentID: a2.ID, Since: now.Add(-40 * 24 * time.Hour), Until: now.Add(-24 * time.Hour), Limit: 1000}); len(r) != 1 || r[0].Kind != "restore" {
		t.Errorf("date range: %v", r)
	}
	page1, page2 := list(server.RunFilter{JobID: job, Limit: 100}), list(server.RunFilter{JobID: job, Limit: 100, Offset: 100})
	if len(page1) != 100 || len(page2) != 20 || page2[0].QueuedAt.After(page1[99].QueuedAt) || page1[99].ID == page2[0].ID {
		t.Errorf("pages: %d %d", len(page1), len(page2))
	}

	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	_, _, body := admin.do("GET", "/runs", nil)
	if strings.Count(body, `class="idlink"`) != 100 || !strings.Contains(body, `href="/runs?page=2"`) || strings.Contains(body, "Newer") {
		t.Errorf("first page: %d runs", strings.Count(body, `class="idlink"`))
	}
	_, _, body = admin.do("GET", "/runs?page=2", nil)
	if strings.Count(body, `class="idlink"`) != 22 || !strings.Contains(body, `href="/runs"`) || strings.Contains(body, "page=3") {
		t.Errorf("second page: %d runs", strings.Count(body, `class="idlink"`))
	}
	_, _, body = admin.do("GET", fmt.Sprintf("/runs?status=failed&job=%d", job), nil)
	if strings.Count(body, `class="idlink"`) != 1 || !strings.Contains(body, `<option value="failed" selected>`) {
		t.Errorf("failed of the job: %d runs", strings.Count(body, `class="idlink"`))
	}
	_, _, body = admin.do("GET", "/runs?type=restore&from=2000-01-01&to=2000-01-02", nil)
	if !strings.Contains(body, "No runs match the filter.") || !strings.Contains(body, `value="2000-01-02"`) {
		t.Error("empty filter result not shown")
	}
	// Old links keep working.
	if code, _, body := admin.do("GET", fmt.Sprintf("/runs?agent=%d", a2.ID), nil); code != 200 || strings.Count(body, `class="idlink"`) != 2 {
		t.Errorf("agent link: %d", code)
	}

	_, _, body = admin.do("GET", fmt.Sprintf("/jobs/%d", job), nil)
	if !strings.Contains(body, fmt.Sprintf(`href="/runs?job=%d"`, job)) {
		t.Error("job page: no link to the older runs")
	}

	_, _, body = admin.do("GET", "/", nil)
	if strings.Contains(body, `title="agent-update"`) {
		t.Error("dashboard shows agent updates by default")
	}
	_, _, body = admin.do("GET", "/?updates=1", nil)
	if !strings.Contains(body, `title="agent-update"`) {
		t.Error("dashboard: agent updates not shown when asked for")
	}
	_, _, body = admin.do("GET", "/?type=restore", nil)
	if !strings.Contains(body, `<option value="restore" selected>`) || strings.Contains(body, `title="backup"`) {
		t.Error("dashboard: run type filter")
	}
}

// TestDashboardJobTypeFilter distinguishes jobs whose runs share the backup
// kind, filters before the dashboard limit, and retains the filter in Activity.
func TestDashboardJobTypeFilter(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	tid, err := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := e.store.EnrollAgent(ctx, api.EnrollRequest{Token: token, Hostname: "pc", OS: "linux", Arch: "amd64", Version: "test"}); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	ids := map[string]int64{}
	now := time.Now()
	for n, kind := range []string{server.JobFiles, server.JobNAS, server.JobM365} {
		id, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobFiles, AgentID: agents[0].ID, TargetID: tid,
			Name: "category-" + kind, Paths: []string{"/srv"}, Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		// The fixture only exercises classification, without setting up a
		// share or a Microsoft tenant.
		if _, err := e.pool.Exec(ctx, "UPDATE jobs SET kind=$1 WHERE id=$2", kind, id); err != nil {
			t.Fatal(err)
		}
		ids[kind] = id
		for i := range 20 {
			if _, err := e.pool.Exec(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, status, repo_url, queued_at, started_at, finished_at)
				VALUES ($1, $2, 'backup', 'manual', 'success', '', $3, $3, $3)`,
				agents[0].ID, id, now.Add(-time.Duration(n*20+i)*time.Minute)); err != nil {
				t.Fatal(err)
			}
		}
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	for kind, id := range ids {
		t.Run(kind, func(t *testing.T) {
			runs, err := e.store.ListRuns(ctx, server.RunFilter{JobKind: kind, Limit: 15})
			if err != nil {
				t.Fatal(err)
			}
			if len(runs) != 15 {
				t.Fatalf("got %d runs, want 15", len(runs))
			}
			for _, run := range runs {
				if run.JobID == nil || *run.JobID != id {
					t.Errorf("wrong job for %s: %+v", kind, run)
				}
			}
			code, _, body := admin.do("GET", "/?type=backup&job_type="+kind, nil)
			_, recent, ok := strings.Cut(body, `id="recent"`)
			if code != 200 || !ok || strings.Count(recent, `class="idlink"`) != 15 {
				t.Fatalf("dashboard: status %d, recent found %v, runs %d", code, ok, strings.Count(recent, `class="idlink"`))
			}
			if !strings.Contains(recent, fmt.Sprintf(`<option value="%s" selected>`, kind)) ||
				!strings.Contains(recent, "category-"+kind) ||
				!strings.Contains(recent, "/runs?job_type="+kind+"&amp;type=backup") {
				t.Error("dashboard selection, matching job, or Activity link missing")
			}
			for other := range ids {
				if other != kind && strings.Contains(recent, "category-"+other) {
					t.Errorf("dashboard includes %s while filtering %s", other, kind)
				}
			}
			code, _, body = admin.do("GET", "/runs?type=backup&job_type="+kind, nil)
			if code != 200 || strings.Count(body, `class="idlink"`) != 20 ||
				!strings.Contains(body, fmt.Sprintf(`<option value="%s" selected>`, kind)) {
				t.Errorf("Activity lost job type %s: status %d, runs %d", kind, code, strings.Count(body, `class="idlink"`))
			}
		})
	}
}
