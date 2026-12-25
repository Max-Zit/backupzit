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
