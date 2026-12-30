package server_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/server"
)

// Who approves a change of LDAP or single sign-on sees what it changes, what
// they saw is what is saved, and the audit log keeps it.
func TestApproverSeesSignInChanges(t *testing.T) {
	e := setup(t)
	old := server.LDAPSettings{URL: "ldaps://dc1.example.local:636", BindDN: "cn=svc", BindPassword: "old-bind-secret", BaseDN: "dc=example", UserFilter: "(uid={username})", AdminGroup: "cn=Backup Admins"}
	if err := e.store.SetSetting(e.ctx, "ldap", old); err != nil {
		t.Fatal(err)
	}
	clients := map[string]*client{}
	for name, role := range map[string]string{"admin2": "admin", "olga": "operator"} {
		id := addUser(t, e, name, role)
		if _, err := e.pool.Exec(e.ctx, `UPDATE users SET created_at=now()-interval '1 day' WHERE id=$1`, id); err != nil {
			t.Fatal(err)
		}
		clients[name] = newClient(t, e)
		clients[name].login(name, "correct-horse-9")
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	if err := e.store.SetSetting(e.ctx, "four_eyes", true); err != nil {
		t.Fatal(err)
	}
	form := url.Values{"enabled": {""}, "url": {old.URL}, "bind_dn": {"cn=svc"}, "bind_password": {"new-bind-secret"}, "base_dn": {"dc=example"}, "user_filter": {old.UserFilter},
		"admin_group": {"cn=Domain Users"}, "reauth_password": {"admin-pass-123"}}
	request := func() int64 {
		t.Helper()
		if _, loc, _ := admin.do("POST", "/settings/ldap", form); !strings.Contains(loc, "msg=Waiting") {
			t.Fatalf("not held: %s", loc)
		}
		var id int64
		if err := e.pool.QueryRow(e.ctx, `SELECT max(id) FROM approvals WHERE status='pending'`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	id := request()
	_, _, page := clients["admin2"].do("GET", "/approvals", nil)
	for _, want := range []string{"cn=Backup Admins", "cn=Domain Users", "Service account password", "changed, the value is not shown"} {
		if !strings.Contains(page, want) {
			t.Errorf("the approver does not see %q", want)
		}
	}
	if strings.Contains(page, "bind-secret") || strings.Contains(page, "Search base") {
		t.Error("the page shows a password or a setting that stays")
	}
	if _, _, page := clients["olga"].do("GET", "/approvals", nil); strings.Contains(page, "Domain Users") {
		t.Error("an operator sees the LDAP settings")
	}

	// The settings change meanwhile: the approver has seen something else.
	approve := func(id int64) string {
		_, loc, _ := clients["admin2"].do("POST", fmt.Sprintf("/approvals/%d/approve", id), url.Values{"reauth_password": {"correct-horse-9"}})
		return unflash(loc)
	}
	newer := old
	newer.ViewerGroup = "cn=Staff"
	if err := e.store.SetSetting(e.ctx, "ldap", newer); err != nil {
		t.Fatal(err)
	}
	if msg := approve(id); !strings.Contains(msg, "changed after this request") {
		t.Errorf("approved over a newer change: %s", msg)
	}
	var now server.LDAPSettings
	if err := e.store.GetSetting(e.ctx, "ldap", &now); err != nil || now != newer {
		t.Errorf("the newer change is gone: %+v %v", now, err)
	}
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/approvals/%d/cancel", id), url.Values{}); !strings.Contains(loc, "msg=") {
		t.Errorf("cannot be cancelled any more: %s", loc)
	}

	if msg := approve(request()); !strings.Contains(msg, "carried out") {
		t.Fatalf("approve: %s", msg)
	}
	if err := e.store.GetSetting(e.ctx, "ldap", &now); err != nil || now.AdminGroup != "cn=Domain Users" || now.BindPassword != "new-bind-secret" || now.ViewerGroup != "" {
		t.Errorf("not saved as requested: %+v %v", now, err)
	}
	detail := e.val(t, `SELECT detail FROM audit_log WHERE action='settings.ldap' ORDER BY id DESC LIMIT 1`)
	if !strings.Contains(detail, `"cn=Backup Admins" → "cn=Domain Users"`) || !strings.Contains(detail, "requested by admin") || strings.Contains(detail, "bind-secret") {
		t.Errorf("audit log: %s", detail)
	}

	// Single sign-on is the same.
	idp := newFakeOIDC(t)
	if _, loc, _ := admin.do("POST", "/settings/sso", url.Values{"reauth_password": {"admin-pass-123"}, "protocol": {"oidc"}, "issuer": {idp.ts.URL}, "client_id": {"console"}, "client_secret": {"s3cret-value"},
		"ca_cert": {idp.caPEM()}, "default_role": {"admin"}}); !strings.Contains(loc, "msg=Waiting") {
		t.Fatalf("SSO not held: %s", loc)
	}
	if _, _, page := clients["admin2"].do("GET", "/approvals", nil); !strings.Contains(page, "Users in none of these groups") || !strings.Contains(page, idp.ts.URL) || strings.Contains(page, "s3cret-value") {
		t.Error("the approver does not see the change of single sign-on, or sees the secret")
	}
	if err := e.pool.QueryRow(e.ctx, `SELECT max(id) FROM approvals WHERE status='pending'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if msg := approve(id); !strings.Contains(msg, "carried out") {
		t.Fatalf("approve SSO: %s", msg)
	}
	if d := e.val(t, `SELECT detail FROM audit_log WHERE action='settings.sso' ORDER BY id DESC LIMIT 1`); !strings.Contains(d, `Users in none of these groups: "cannot sign in" → "Administrator"`) || strings.Contains(d, "s3cret-value") {
		t.Errorf("audit log: %s", d)
	}
}
