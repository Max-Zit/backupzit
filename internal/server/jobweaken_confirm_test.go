package server_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/server"
)

// Switching the RPO off and removing the command before the backup ask for the
// password in a job and in a job for several agents, an operator for their own;
// with four-eyes approval they wait, and the page says what goes.
func TestRPOAndPreCommandConfirmed(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test"); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	tid, _ := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	opts := server.JobOptions{RPOHours: 26, PreCommand: "dump"}
	job, err := e.store.CreateJob(ctx, server.Job{AgentID: agents[0].ID, TargetID: tid, Name: "db", Paths: []string{"/d"}, Enabled: true, Schedule: `{"kind":"manual"}`, Options: opts})
	if err != nil {
		t.Fatal(err)
	}
	group, err := e.store.CreateJobGroup(ctx, server.JobGroup{Kind: "files", Name: "all", Scope: "all", TargetID: tid, Paths: []string{"/d"}, Schedule: `{"kind":"manual"}`, Options: opts})
	if err != nil {
		t.Fatal(err)
	}
	addUser(t, e, "olga", "operator")
	addUser(t, e, "admin2", "admin")
	admin, op, admin2 := newClient(t, e), newClient(t, e), newClient(t, e)
	admin.login("admin", "admin-pass-123")
	op.login("olga", "correct-horse-9")
	admin2.login("admin2", "correct-horse-9")
	edit := func(c *client, what, rpo, pre, pw string) string {
		t.Helper()
		f := url.Values{"name": {"db"}, "scope": {"all"}, "paths": {"/d"}, "sched_kind": {"manual"}, "rpo_hours": {rpo}, "pre_command": {pre}, "reauth_password": {pw}}
		p := fmt.Sprintf("/jobs/%d/edit", job)
		if what == "group" {
			p = fmt.Sprintf("/job-groups/%d/edit", group)
		}
		_, loc, _ := c.do("POST", p, f)
		return unflash(loc)
	}
	options := func(what string) string {
		o := server.JobOptions{}
		if what == "group" {
			g, _ := e.store.GetJobGroup(ctx, group)
			o = g.Options
		} else {
			j, _ := e.store.GetJob(ctx, job)
			o = j.Options
		}
		return fmt.Sprintf("%d %s", o.RPOHours, o.PreCommand)
	}
	for _, what := range []string{"job", "group"} {
		if got := edit(admin, what, "48", "dump", ""); options(what) != "48 dump" {
			t.Errorf("%s: another RPO: %s", what, got)
		}
		if got := edit(admin, what, "", "dump", ""); !strings.Contains(got, "password") || options(what) != "48 dump" {
			t.Errorf("%s: RPO off without a password: %s", what, got)
		}
		if got := edit(admin, what, "48", "", ""); !strings.Contains(got, "password") || options(what) != "48 dump" {
			t.Errorf("%s: command removed without a password: %s", what, got)
		}
		if got := edit(op, what, "", "", "correct-horse-9"); options(what) != "0 dump" {
			t.Errorf("%s: RPO off by the operator: %s", what, got)
		}
		if got := edit(admin, what, "26", "", "admin-pass-123"); options(what) != "26 " {
			t.Errorf("%s: command removed: %s", what, got)
		}
		edit(admin, what, "26", "dump", "admin-pass-123")
	}
	if _, _, page := op.do("GET", fmt.Sprintf("/jobs/%d/edit", job), nil); !strings.Contains(page, `name="reauth_password"`) {
		t.Error("the operator cannot confirm on the form")
	}

	if _, loc, _ := admin.do("POST", "/settings/four-eyes", url.Values{"four_eyes": {"on"}}); !strings.Contains(loc, "msg=") {
		t.Fatal(loc)
	}
	for _, what := range []string{"job", "group"} {
		if got := edit(admin, what, "", "", ""); !strings.Contains(got, "Waiting for approval") || options(what) != "26 dump" {
			t.Fatalf("%s: not held: %s %s", what, got, options(what))
		}
		_, _, page := admin2.do("GET", "/approvals", nil)
		for _, want := range []string{"The RPO is switched off", "The command before the backup is removed"} {
			if !strings.Contains(page, want) {
				t.Errorf("%s: the approver does not see %q", what, want)
			}
		}
		var id int64
		if err := e.pool.QueryRow(ctx, `SELECT id FROM approvals WHERE status='pending'`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, loc, _ := admin2.do("POST", fmt.Sprintf("/approvals/%d/approve", id), url.Values{}); options(what) != "0 " {
			t.Errorf("%s: approved: %s, %s", what, options(what), unflash(loc))
		}
		// Another command and a much higher RPO wait too.
		if _, err := e.pool.Exec(ctx, map[string]string{"job": `UPDATE jobs`, "group": `UPDATE job_groups`}[what]+` SET options=options||'{"rpo_hours":26,"pre_command":"dump"}' WHERE id=$1`, map[string]int64{"job": job, "group": group}[what]); err != nil {
			t.Fatal(err)
		}
		if got := edit(admin, what, "8760", "dump --password=n3w", "admin-pass-123"); !strings.Contains(got, "Waiting for approval") || options(what) != "26 dump" {
			t.Fatalf("%s: changed command not held: %s %s", what, got, options(what))
		}
		_, _, page = admin2.do("GET", "/approvals", nil)
		if !strings.Contains(page, "The RPO is raised: 26 h → 8760 h") || !strings.Contains(page, "The command before the backup is changed") || !strings.Contains(page, "dump → dump --password=n3w") {
			t.Errorf("%s: what the approver sees of the changed command", what)
		}
		if _, _, page := op.do("GET", "/approvals", nil); strings.Contains(page, "n3w") {
			t.Errorf("%s: an operator sees the command", what)
		}
		if err := e.pool.QueryRow(ctx, `SELECT id FROM approvals WHERE status='pending'`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, loc, _ := admin2.do("POST", fmt.Sprintf("/approvals/%d/approve", id), url.Values{}); options(what) != "8760 dump --password=n3w" {
			t.Errorf("%s: changed command approved: %s, %s", what, options(what), unflash(loc))
		}
		if n := e.count(t, `SELECT count(*) FROM approvals WHERE status<>'pending' AND (payload::text LIKE '%n3w%' OR payload ? 'pre_command_sealed')`); n != 0 {
			t.Errorf("%s: the command stays in the decided request", what)
		}
	}
	if n := e.count(t, `SELECT count(*) FROM audit_log WHERE action='job.update' AND detail LIKE '%command before the backup changed: sha256:%(requested by admin)'`); n != 2 {
		t.Errorf("%d audit entries of the approved commands", n)
	}
}
