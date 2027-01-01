package server_test

import (
	"fmt"
	"html"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/server"
	"github.com/max-zit/backupzit/internal/testutil"
)

type foureyes struct {
	*env
	t             *testing.T
	admin, second *client
	secondID      int64
}

// newFourEyes is a console with four-eyes approval and two administrators.
func newFourEyes(t *testing.T) *foureyes {
	x := &foureyes{env: setup(t), t: t}
	x.exec(`UPDATE users SET email='ana@example.com' WHERE username='admin'`)
	x.secondID = x.user("bob", "admin", "bob@example.com")
	x.admin, x.second = newClient(t, x.env), newClient(t, x.env)
	x.admin.login("admin", "admin-pass-123")
	x.second.login("bob", "correct-horse-9")
	if _, loc, _ := x.admin.do("POST", "/settings/four-eyes", url.Values{"four_eyes": {"on"}}); !strings.Contains(loc, "msg=") {
		t.Fatal(loc)
	}
	return x
}

func (x *foureyes) exec(q string, args ...any) {
	x.t.Helper()
	if _, err := x.pool.Exec(x.ctx, q, args...); err != nil {
		x.t.Fatal(err)
	}
}

func (x *foureyes) user(name, role, email string) int64 {
	x.t.Helper()
	id := addUser(x.t, x.env, name, role)
	x.exec(`UPDATE users SET email=$2, created_at=now()-interval '1 day' WHERE id=$1`, id, email)
	return id
}

func (x *foureyes) pending() (id int64) {
	x.t.Helper()
	if err := x.pool.QueryRow(x.ctx, `SELECT id FROM approvals WHERE status='pending'`).Scan(&id); err != nil {
		x.t.Fatal(err)
	}
	return id
}

func (x *foureyes) page(c *client) string {
	_, _, page := c.do("GET", "/approvals", nil)
	return html.UnescapeString(page)
}

func (x *foureyes) approve(c *client) string {
	_, loc, _ := c.do("POST", fmt.Sprintf("/approvals/%d/approve", x.pending()), url.Values{})
	return unflash(loc)
}

func (x *foureyes) audited(action, part string) bool {
	entries, _ := x.store.ListAudit(x.ctx, 50)
	for _, a := range entries {
		if a.Action == action && strings.Contains(a.Detail, part) {
			return true
		}
	}
	return false
}

// Who approves the removal of an agent is told that its backups go, and whose
// else: on the page, in the mail and in the audit log.
func TestApproverSeesRemovedBackups(t *testing.T) {
	x := newFourEyes(t)
	smtp, err := testutil.StartSMTPServer()
	if err != nil {
		t.Fatal(err)
	}
	defer smtp.Close()
	host, port, _ := net.SplitHostPort(smtp.Addr)
	x.admin.do("POST", "/settings/email", url.Values{"action": {"save"}, "enabled": {"on"}, "host": {host}, "port": {port}, "security": {"none"},
		"from": {"backup@example.com"}, "to": {"it@example.com"}, "on_failure": {"on"}})
	for range 2 {
		token, _, _ := x.store.CreateEnrollmentToken(x.ctx, time.Hour)
		if _, err := agent.Enroll(x.ctx, x.ts.URL, token, x.fp, "0.88.0"); err != nil {
			t.Fatal(err)
		}
	}
	agents, _ := x.store.ListAgents(x.ctx)
	x.exec(`UPDATE agents SET hostname='node-b' WHERE id=$1`, agents[1].ID)
	tid, _ := x.store.CreateTarget(x.ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	for _, a := range agents {
		x.exec(`INSERT INTO runs(agent_id, kind, trigger, status, repo_url, target_id, snapshot_id, finished_at) VALUES($1,'vm-backup','manual','success','repo-1',$2,$3,now())`, a.ID, tid, fmt.Sprint("s", a.ID))
	}
	remove := func(backups string) {
		t.Helper()
		f := url.Values{"backups": {backups}, "uninstall": {"on"}, "confirm": {agents[0].Hostname}, "reauth_password": {"admin-pass-123"}}
		if _, loc, _ := x.admin.do("POST", fmt.Sprintf("/agents/%d/delete", agents[0].ID), f); !strings.Contains(loc, "msg=Waiting") {
			t.Fatalf("%s: %s", backups, unflash(loc))
		}
	}
	remove("keep")
	if p := x.page(x.second); !strings.Contains(p, "Keep all backups") || strings.Contains(p, "Delete all backups") {
		t.Error("keep: the page does not say so")
	}
	x.admin.do("POST", fmt.Sprintf("/approvals/%d/cancel", x.pending()), url.Values{})
	remove("all")
	p := x.page(x.second)
	msgs := smtp.Messages()
	mail := strings.ReplaceAll(msgs[len(msgs)-1].Data, "=\r\n", "")
	for _, want := range []string{"Delete all backups of this agent", "Uninstall the agent from the computer", "node-b"} {
		if !strings.Contains(p, want) {
			t.Errorf("page lacks %q", want)
		}
		if !strings.Contains(mail, want) {
			t.Errorf("mail lacks %q: %s", want, mail)
		}
		if !x.audited("approval.request", want) {
			t.Errorf("audit log lacks %q", want)
		}
	}
}

// A shorter retention of a job for several agents is shown with the old one,
// alone and beside other changes, and noted when it is carried out.
func TestApproverSeesShorterRetentionOfGroup(t *testing.T) {
	x := newFourEyes(t)
	tid, _ := x.store.CreateTarget(x.ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	g := server.JobGroup{Kind: "files", Name: "all", Scope: "all", TargetID: tid, Paths: []string{"/d"}, Schedule: `{"kind":"manual"}`}
	g.Retention.KeepDaily = 30
	gid, err := x.store.CreateJobGroup(x.ctx, g)
	if err != nil {
		t.Fatal(err)
	}
	for _, excludes := range []string{"", "*.tmp"} {
		if _, loc, _ := x.admin.do("POST", fmt.Sprintf("/job-groups/%d/edit", gid), url.Values{"name": {"all"}, "scope": {"all"}, "paths": {"/d"}, "excludes": {excludes}, "sched_kind": {"manual"}, "keep_daily": {"1"}}); !strings.Contains(loc, "msg=Waiting") {
			t.Fatalf("not held: %s", unflash(loc))
		}
		if p := x.page(x.second); !strings.Contains(p, "Shorter retention: keep 30 daily → keep 1 daily") {
			t.Errorf("excludes %q: the approver does not see the retention", excludes)
		}
		if excludes == "" {
			x.admin.do("POST", fmt.Sprintf("/approvals/%d/cancel", x.pending()), url.Values{})
		}
	}
	if got := x.approve(x.second); !strings.Contains(got, "carried out") {
		t.Fatal(got)
	}
	if !x.audited("group.update", "retention changed: keep 30 daily → keep 1 daily") {
		t.Error("the carried out retention is not in the audit log")
	}
}

// One person with two accounts of one address cannot give one of them another
// address alone and then approve with it. Rights are taken away at once.
func TestNewAddressWaits(t *testing.T) {
	x := newFourEyes(t)
	second := x.user("ana2", "admin", "ana@example.com")
	vera := x.user("vera", "viewer", "vera@example.com")
	email := func(id int64) (s string) {
		if err := x.pool.QueryRow(x.ctx, `SELECT email||' '||role||' '||disabled FROM users WHERE id=$1`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	edit := func(c *client, id int64, role, mail string, more ...string) string {
		f := url.Values{"role": {role}, "email": {mail}, "reauth_password": {c.pw}}
		for _, m := range more {
			f.Set(m, "on")
		}
		_, loc, _ := c.do("POST", fmt.Sprintf("/users/%d", id), f)
		return unflash(loc)
	}
	for _, to := range []string{"other@example.com", ""} {
		if got := edit(x.admin, second, "admin", to); !strings.Contains(got, "Waiting for approval") || email(second) != "ana@example.com admin false" {
			t.Errorf("address %q: %s, %s", to, got, email(second))
		}
		x.admin.do("POST", fmt.Sprintf("/approvals/%d/cancel", x.pending()), url.Values{})
	}
	if got := edit(x.admin, second, "admin", "nonsense"); !strings.Contains(got, "invalid email") {
		t.Errorf("nonsense: %s", got)
	}
	// Lowered and disabled now, the address waits.
	if got := edit(x.admin, second, "operator", "other@example.com", "disabled"); !strings.Contains(got, "Waiting for approval") || email(second) != "ana@example.com operator true" {
		t.Errorf("lowered: %s, %s", got, email(second))
	}
	if p := x.page(x.second); !strings.Contains(p, "Email: ana@example.com → other@example.com") {
		t.Error("the approver does not see the address")
	}
	viewer := newClient(t, x.env)
	viewer.login("vera", "correct-horse-9")
	if p := x.page(viewer); strings.Contains(p, "ana@example.com") {
		t.Error("a viewer sees the address")
	}
	if got := x.approve(x.second); email(second) != "other@example.com operator true" {
		t.Errorf("approved: %s, %s", got, email(second))
	}
	if !x.audited("user.update", "Email: ana@example.com → other@example.com (requested by admin)") {
		t.Error("the carried out address is not in the audit log")
	}
	// Who cannot approve anything: as before.
	if edit(x.admin, vera, "viewer", "v@example.com"); email(vera) != "v@example.com viewer false" {
		t.Errorf("viewer: %s", email(vera))
	}
	// Her own address is for the other administrator to approve; of two
	// administrators one changes the other alone, for nobody is left to ask.
	var own int64
	if err := x.pool.QueryRow(x.ctx, `SELECT id FROM users WHERE username='admin'`).Scan(&own); err != nil {
		t.Fatal(err)
	}
	if got := edit(x.admin, own, "admin", "new@example.com"); !strings.Contains(got, "Waiting for approval") {
		t.Errorf("own address: %s", got)
	}
	x.admin.do("POST", fmt.Sprintf("/approvals/%d/cancel", x.pending()), url.Values{})
	if got := edit(x.admin, x.secondID, "admin", "bob2@example.com"); email(x.secondID) != "bob2@example.com admin false" {
		t.Errorf("the only other administrator: %s", got)
	}
	if !x.audited("user.update", "nobody else could approve it") {
		t.Error("the audit log does not say why it did not wait")
	}
}

// An account that lost its rights, got another address and is to have them
// again: the approver is told about the address.
func TestRoleRequestTellsRecentAddress(t *testing.T) {
	x := newFourEyes(t)
	second := x.user("ana2", "operator", "ana@example.com")
	save := func(role, mail string) string {
		_, loc, _ := x.admin.do("POST", fmt.Sprintf("/users/%d", second), url.Values{"role": {role}, "email": {mail}, "reauth_password": {"admin-pass-123"}})
		return unflash(loc)
	}
	const hint = "The email address of this account was changed on " // and the time
	save("viewer", "ana@example.com")
	save("viewer", "other@example.com")
	if got := save("operator", "other@example.com"); !strings.Contains(got, "Waiting") {
		t.Fatal(got)
	}
	if !strings.Contains(x.page(x.second), hint+time.Now().Format("2006-01-02")) || !x.audited("approval.request", hint) {
		t.Error("the approver is not told that the address is new")
	}
	x.exec(`UPDATE users SET email_changed_at=now()-interval '31 days' WHERE id=$1`, second)
	if strings.Contains(x.page(x.second), hint) {
		t.Error("an address of more than 30 days is pointed out")
	}
}

// A request for more rights shows a changed address and name, and is not
// carried out over newer ones.
func TestRoleRequestShowsAddress(t *testing.T) {
	x := newFourEyes(t)
	vera := x.user("vera", "viewer", "vera@example.com")
	raise := func() {
		t.Helper()
		if _, loc, _ := x.admin.do("POST", fmt.Sprintf("/users/%d", vera), url.Values{"role": {"admin"}, "email": {"v@example.com"}, "display_name": {"Vera V"}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "msg=Waiting") {
			t.Fatal(unflash(loc))
		}
	}
	raise()
	p := x.page(x.second)
	for _, want := range []string{"Role: Viewer → Administrator", "Email: vera@example.com → v@example.com", "Full name: — → Vera V"} {
		if !strings.Contains(p, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	x.exec(`UPDATE users SET email='newer@example.com' WHERE id=$1`, vera)
	if got := x.approve(x.second); !strings.Contains(got, "changed after the request") {
		t.Errorf("over a newer address: %s", got)
	}
	raise()
	if got := x.approve(x.second); !strings.Contains(got, "carried out") || !x.audited("user.update", "Email: newer@example.com → v@example.com") {
		t.Errorf("approved: %s", got)
	}
}
