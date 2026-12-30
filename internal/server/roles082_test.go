package server_test

import (
	"fmt"
	"html"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/server"
)

// 0.82: a restore operator must not write files on the console's own
// computer (the agent writes as root), by any route.
func TestRestoreOntoConsoleHostIsForAdministrators(t *testing.T) {
	x := newRemoveEnv(t, "test")
	defer server.UseConsoleHost(x.host)()
	x.admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {"helpdesk"}, "role": {"restore"}, "password": {"correct-horse-9"}, "password2": {"correct-horse-9"}})
	hd := newClient(t, x.e)
	hd.login("helpdesk", "correct-horse-9")
	var run int64
	if err := x.e.pool.QueryRow(x.e.ctx, `SELECT id FROM runs WHERE agent_id=$1 AND kind='backup' AND status='success' ORDER BY id DESC LIMIT 1`, x.agentID).Scan(&run); err != nil {
		t.Fatal(err)
	}
	const why = "computer the console runs on"
	forms := map[string]url.Values{
		"restore":            {"agent_id": {fmt.Sprint(x.agentID)}, "target": {"/"}, "includes": {"/x"}},
		"restore, own agent": {"mode": {"original"}},
		"files-pick-restore": {"agent_id": {fmt.Sprint(x.agentID)}, "target": {"/"}, "sel": {"x"}},
		"files-restore":      {"agent_id": {fmt.Sprint(x.agentID)}, "target": {"/"}, "sel": {"x"}},
	}
	for what, f := range forms {
		p, _, _ := strings.Cut(what, ",")
		_, loc, _ := hd.do("POST", fmt.Sprintf("/runs/%d/%s", run, p), f)
		if u, _ := url.QueryUnescape(loc); !strings.Contains(u, why) {
			t.Errorf("%s: %s", what, u)
		}
	}
	// A Linux system: the agent that gets it counts, not the one it came from.
	var other int64
	if err := x.e.pool.QueryRow(x.e.ctx, `INSERT INTO agents(uuid, hostname, repo_dir, os, secret_hash) SELECT gen_random_uuid()::text, 'other-pc', 'other_1', 'Debian GNU/Linux 13', secret_hash FROM agents LIMIT 1 RETURNING id`).Scan(&other); err != nil {
		t.Fatal(err)
	}
	var sys int64
	if err := x.e.pool.QueryRow(x.e.ctx, `INSERT INTO runs(agent_id, kind, trigger, repo_url, target_id, status, snapshot_id, started_at, finished_at)
		SELECT $1,'system-backup','manual',repo_url,target_id,'success','ff',now(),now() FROM runs WHERE id=$2 RETURNING id`, other, run).Scan(&sys); err != nil {
		t.Fatal(err)
	}
	for to, refused := range map[int64]bool{x.agentID: true, other: false} {
		_, loc, _ := hd.do("POST", fmt.Sprintf("/runs/%d/restore", sys), url.Values{"kind": {"system"}, "mode": {"disk"}, "disk_agent_id": {fmt.Sprint(to)}, "device": {"/dev/sdb"}, "confirm_erase": {"on"}})
		if u, _ := url.QueryUnescape(loc); strings.Contains(u, why) != refused {
			t.Errorf("system restore to agent %d (console's: %v): %s", to, refused, u)
		}
	}
	tok := apiToken(t, hd, "restore")
	if code, body := apiPost(t, x.e, tok, fmt.Sprintf("/api/v1/runs/%d/restore", run), `{"target":"/"}`); code != 403 || !strings.Contains(body, why) {
		t.Errorf("API: %d %s", code, body)
	}
	if _, loc, _ := x.admin.do("POST", fmt.Sprintf("/runs/%d/restore", run), forms["restore"]); !strings.Contains(loc, "msg=") {
		t.Errorf("administrator: %s", loc)
	}
	server.UseConsoleHost("elsewhere")
	if _, loc, _ := hd.do("POST", fmt.Sprintf("/runs/%d/restore", run), forms["restore"]); !strings.Contains(loc, "msg=") {
		t.Errorf("another computer: %s", loc)
	}
}

// 0.82: the second person confirms who they are for every approval, and the
// audit log tells who gets the alerts and that a group's command changed.
func TestApprovalNeedsTheApprover(t *testing.T) {
	e := setup(t)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	const pw = "correct-horse-9"
	admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {"admin2"}, "role": {"admin"}, "password": {pw}, "password2": {pw}})
	time.Sleep(1100 * time.Millisecond) // the approver's account is older than the request
	if _, loc, _ := admin.do("POST", "/settings/four-eyes", url.Values{"four_eyes": {"on"}}); !strings.Contains(loc, "msg=") {
		t.Fatal(loc)
	}
	admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {"mallory"}, "role": {"admin"}, "password": {pw}, "password2": {pw}})
	var id int64
	if err := e.pool.QueryRow(e.ctx, `SELECT id FROM approvals WHERE status='pending'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	b := newClient(t, e)
	b.login("admin2", pw)
	if _, _, page := b.do("GET", "/approvals", nil); !strings.Contains(page, `name="reauth_password"`) {
		t.Error("the page does not ask the approver to confirm")
	}
	for _, f := range []url.Values{{"unconfirmed": {"1"}}, {"reauth_password": {"wrong-password"}}} {
		if _, loc, _ := b.do("POST", fmt.Sprintf("/approvals/%d/approve", id), f); !strings.Contains(loc, "err=") {
			t.Errorf("approved with %v: %s", f, loc)
		}
	}
	if _, loc, _ := b.do("POST", fmt.Sprintf("/approvals/%d/approve", id), url.Values{"reauth_password": {pw}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("approve: %s", loc)
	}
	mail := url.Values{"action": {"save"}, "enabled": {"on"}, "host": {"mail.example.com"}, "port": {"25"}, "security": {"none"}, "from": {"b@example.com"}, "to": {"it@example.com"}, "on_failure": {"on"}}
	admin.do("POST", "/settings/email", mail)
	mail.Set("to", "attacker@example.net")
	admin.do("POST", "/settings/email", mail)
	if _, _, page := admin.do("GET", "/audit", nil); !strings.Contains(html.UnescapeString(page), `recipients: "it@example.com" → "attacker@example.net"`) {
		t.Error("the audit log does not name the new recipients")
	}
}

// 0.82: an operator removes an agent but does not delete its backups, nor
// approves that.
func TestOperatorKeepsBackupsOfARemovedAgent(t *testing.T) {
	x := newRemoveEnv(t, "test")
	const pw = "correct-horse-9"
	for name, role := range map[string]string{"olga": "operator", "admin2": "admin"} {
		x.admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {name}, "role": {role}, "password": {pw}, "password2": {pw}})
	}
	op := newClient(t, x.e)
	op.login("olga", pw)
	page := fmt.Sprintf("/agents/remove/%d", x.agentID)
	del := fmt.Sprintf("/agents/%d/delete", x.agentID)
	if _, _, body := op.do("GET", page, nil); !strings.Contains(body, `value="keep"`) || strings.Contains(body, `value="all"`) {
		t.Error("the operator's page offers to delete backups, or not to keep them")
	}
	if _, _, body := x.admin.do("GET", page, nil); !strings.Contains(body, `value="all"`) {
		t.Error("the administrator's page lacks the choice")
	}
	for _, b := range []string{"last", "all"} {
		_, loc, _ := op.do("POST", del, url.Values{"backups": {b}, "confirm": {x.host}, "reauth_password": {pw}})
		if !strings.Contains(loc, "err=") || !x.agentExists() || x.snapshots(t) != 3 {
			t.Fatalf("%s: %s", b, loc)
		}
	}
	// The second user needs the right too.
	x.admin.do("POST", "/settings/four-eyes", url.Values{"four_eyes": {"on"}})
	if _, loc, _ := x.admin.do("POST", del, url.Values{"backups": {"all"}, "confirm": {x.host}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "msg=Waiting") {
		t.Fatalf("not held: %s", loc)
	}
	var id int64
	if err := x.e.pool.QueryRow(x.e.ctx, `SELECT id FROM approvals WHERE status='pending'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	op.do("POST", fmt.Sprintf("/approvals/%d/approve", id), url.Values{"reauth_password": {pw}})
	if !x.agentExists() || x.snapshots(t) != 3 {
		t.Fatal("an operator approved deleting the backups")
	}
	x.admin.do("POST", fmt.Sprintf("/approvals/%d/cancel", id), nil)
	// Keeping them is the operator's to do; the administrator approves.
	if _, loc, _ := op.do("POST", del, url.Values{"backups": {"keep"}}); !strings.Contains(loc, "msg=Waiting") {
		t.Fatalf("operator, keep: %s", loc)
	}
	if err := x.e.pool.QueryRow(x.e.ctx, `SELECT max(id) FROM approvals`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	a2 := newClient(t, x.e)
	a2.login("admin2", pw)
	if _, loc, _ := a2.do("POST", fmt.Sprintf("/approvals/%d/approve", id), url.Values{"reauth_password": {pw}}); !strings.Contains(loc, "msg=") || x.agentExists() {
		t.Fatalf("approve: %s", loc)
	}
	if x.snapshots(t) != 3 {
		t.Error("the backups are gone")
	}
	if _, loc, _ := op.do("POST", del, url.Values{"backups": {"all"}, "confirm": {x.host}, "reauth_password": {pw}}); !strings.Contains(loc, "err=") {
		t.Errorf("deleted later by the operator: %s", loc)
	}
}

// 0.82 review: approvers who sign in through single sign-on and have no
// two-factor code here approve with a confirming sign-in of the last ten minutes;
// deleting backups keeps asking for the code.
func TestSingleSignOnUserApproves(t *testing.T) {
	x := newRemoveEnv(t, "test")
	const pw = "correct-horse-9"
	x.admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {"sina"}, "role": {"admin"}, "password": {pw}, "password2": {pw}})
	b := newClient(t, x.e)
	b.login("sina", pw)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := x.e.pool.Exec(x.e.ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE users SET source='sso' WHERE username='sina'`)
	x.admin.do("POST", "/settings/four-eyes", url.Values{"four_eyes": {"on"}})
	request := func(form url.Values, p string) int64 {
		t.Helper()
		if _, loc, _ := x.admin.do("POST", p, form); !strings.Contains(loc, "msg=Waiting") {
			t.Fatalf("not held: %s", loc)
		}
		var id int64
		if err := x.e.pool.QueryRow(x.e.ctx, `SELECT max(id) FROM approvals WHERE status='pending'`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	approve := func(id int64) string {
		_, loc, _ := b.do("POST", fmt.Sprintf("/approvals/%d/approve", id), url.Values{"unconfirmed": {"1"}})
		return loc
	}
	id := request(url.Values{"reauth_password": {"admin-pass-123"}, "username": {"fourth"}, "role": {"admin"}, "password": {pw}, "password2": {pw}}, "/users")
	if loc := approve(id); !strings.Contains(loc, "err=") {
		t.Errorf("approved with an ordinary sign-in: %s", loc)
	}
	exec(`UPDATE sessions SET confirmed_at=now()-interval '11 minutes' WHERE user_id=(SELECT id FROM users WHERE username='sina')`)
	if loc := approve(id); !strings.Contains(loc, "err=") {
		t.Errorf("approved with a confirmation of eleven minutes ago: %s", loc)
	}
	exec(`UPDATE sessions SET confirmed_at=now() WHERE user_id=(SELECT id FROM users WHERE username='sina')`)
	if loc := approve(id); !strings.Contains(loc, "msg=") {
		t.Errorf("not approved with a new confirmation: %s", loc)
	}
	del := request(url.Values{"backups": {"all"}, "confirm": {x.host}, "reauth_password": {"admin-pass-123"}}, fmt.Sprintf("/agents/%d/delete", x.agentID))
	if loc := approve(del); !strings.Contains(loc, "err=") || !x.agentExists() {
		t.Errorf("backups deleted without a code: %s", loc)
	}
}
