package server_test

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// Accounts that are gone from the tenant are listed on the job, told once, and
// removed only with the right and the confirmation of deleting backups; one
// that is there again leaves the list.
func TestM365GoneOnTheConsole(t *testing.T) {
	e, a, _, target := localStartEnv(t)
	var j int64
	if err := e.pool.QueryRow(e.ctx, `INSERT INTO jobs(agent_id, target_id, name, kind, paths, excludes, schedule, enabled) VALUES($1,$2,'tenant','m365','{}','{}','',true) RETURNING id`, a, target).Scan(&j); err != nil {
		t.Fatal(err)
	}
	since := time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)
	run := func(d api.M365Details) {
		t.Helper()
		var id int64
		b, _ := json.Marshal(d)
		if err := e.pool.QueryRow(e.ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, repo_url, target_id, status, details, finished_at) VALUES($1,$2,'backup','manual','r',$3,'success',$4,now()) RETURNING id`, a, j, target, b).Scan(&id); err != nil {
			t.Fatal(err)
		}
		e.srv.M365GoneAfter(e.ctx, id)
		e.srv.WaitCleanups()
	}
	names := func(where string) string {
		return e.val(t, `SELECT COALESCE(string_agg(name, ' ' ORDER BY name), '') FROM m365_gone WHERE `+where)
	}
	gone := func(n ...string) (out []api.M365Gone) {
		for _, x := range n {
			out = append(out, api.M365Gone{Name: x, Since: since})
		}
		return out
	}
	run(api.M365Details{GoneKnown: true, Gone: gone("bob@t.test", "eva@t.test")})
	if n := names("told AND removed_at IS NULL"); n != "bob@t.test eva@t.test" {
		t.Fatalf("noted: %q", n)
	}
	run(api.M365Details{}) // an agent that does not know: nothing changes
	if n := names("true"); n != "bob@t.test eva@t.test" {
		t.Errorf("after an older agent: %q", n)
	}
	admin, op := newClient(t, e), newClient(t, e)
	admin.login("admin", "admin-pass-123")
	if _, _, body := admin.do("GET", "/", nil); !strings.Contains(body, "2 accounts or sites are no longer in Microsoft 365") {
		t.Error("not on the dashboard")
	}
	page := fmt.Sprintf("/jobs/%d", j)
	if _, _, body := admin.do("GET", page, nil); !strings.Contains(body, "bob@t.test") || !strings.Contains(body, "m365-gone-remove") {
		t.Error("not on the job page")
	}
	if _, err := e.store.CreateUser(e.ctx, server.User{Username: "op", Role: "operator"}, "operator-pass-1"); err != nil {
		t.Fatal(err)
	}
	op.login("op", "operator-pass-1")
	if code, _, _ := op.do("POST", page+"/m365-gone-remove", url.Values{"name": {"bob@t.test"}, "reauth_password": {"operator-pass-1"}}); code != 403 {
		t.Errorf("an operator removes the last copy: %d", code)
	}
	remove := func(name, pw string) string {
		_, loc, _ := admin.do("POST", page+"/m365-gone-remove", url.Values{"name": {name}, "reauth_password": {pw}})
		return loc
	}
	if loc := remove("bob@t.test", "wrong"); !strings.Contains(loc, "err=") {
		t.Error("removed without the password")
	}
	if loc := remove("ana@t.test", "admin-pass-123"); !strings.Contains(loc, "err=") {
		t.Error("removed an account that is not gone")
	}
	if loc := remove("bob@t.test", "admin-pass-123"); !strings.Contains(loc, "msg=") {
		t.Errorf("remove: %s", loc)
	}
	if f, err := e.store.M365Forget(e.ctx, j); err != nil || strings.Join(f, " ") != "bob@t.test" {
		t.Errorf("told to the agent: %v %v", f, err)
	}
	run(api.M365Details{GoneKnown: true}) // Eva is back, Bob stays forgotten
	if n := names("true"); n != "bob@t.test" {
		t.Errorf("after Eva came back: %q", n)
	}
	run(api.M365Details{GoneKnown: true, Back: []string{"Bob@t.test"}})
	if n := names("true"); n != "" {
		t.Errorf("after Bob came back: %q", n)
	}
}

// An agent before 0.85 would leave out what a job keeps of deleted accounts: it
// gets no backup of such a job, also when the job came back from a removed agent.
func TestM365KeptNeedsAgent085(t *testing.T) {
	fakeTenant(t, "User.Read.All", "Mail.Read", "Files.Read.All")
	e, a, _, target := localStartEnv(t)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	if _, loc, _ := admin.do("POST", "/jobs", url.Values{"name": {"tenant"}, "kind": {"m365"}, "agent_id": {fmt.Sprint(a)}, "target_id": {fmt.Sprint(target)},
		"m365_form": {"1"}, "m365_tenant": {testTenant}, "m365_client": {testClient}, "m365_secret": {"app-secret-value"},
		"m365_mail": {"on"}, "m365_onedrive": {"on"}, "sched_kind": {"manual"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("create: %s", loc)
	}
	jobs, err := e.store.ListJobs(e.ctx)
	if err != nil || len(jobs) != 1 {
		t.Fatal(jobs, err)
	}
	j := jobs[0].ID
	try := func(what, version string, want bool) {
		t.Helper()
		if _, err := e.pool.Exec(e.ctx, `UPDATE agents SET version=$2 WHERE id=$1`, a, version); err != nil {
			t.Fatal(err)
		}
		run, err := e.store.QueueBackup(e.ctx, j, "manual")
		if err != nil {
			t.Fatal(err)
		}
		_, err = e.srv.APIRun(e.ctx, run)
		if (err == nil) != want || err != nil && !strings.Contains(err.Error(), "0.85.0") {
			t.Errorf("%s, agent %s: %v", what, version, err)
		}
		if _, err := e.pool.Exec(e.ctx, `DELETE FROM runs WHERE id=$1`, run); err != nil {
			t.Fatal(err)
		}
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := e.pool.Exec(e.ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	try("nothing kept", "0.84.0", true)
	exec(`INSERT INTO m365_gone(job_id, name, since) VALUES($1,'bob@t.test',now())`, j)
	try("kept", "0.84.0", false)
	try("kept", "0.85.0", true)
	exec(`UPDATE m365_gone SET removed_at=now()`)
	try("removed", "0.84.0", true)
	d, _ := json.Marshal(api.M365Details{GoneKnown: true, Gone: []api.M365Gone{{Name: "Bob@t.test"}}})
	exec(`INSERT INTO runs(agent_id, job_id, kind, trigger, repo_url, target_id, status, details, finished_at) VALUES($1,$2,'backup','manual','r',$3,'success',$4,now())`, a, j, target, d)
	try("removed since the last backup", "0.84.0", true)
	exec(`DELETE FROM m365_gone`) // with the removed agent
	try("only the last backup names it", "0.84.0", false)
	try("only the last backup names it", "0.85.0", true)
}
