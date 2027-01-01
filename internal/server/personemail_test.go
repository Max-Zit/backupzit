package server_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
)

// Accounts with one e-mail address are one person: it cannot approve its own
// request with the second one, and is not two administrators.
func TestOnePersonWithTwoAccounts(t *testing.T) {
	e := setup(t)
	const pw = "correct-horse-9"
	ids := map[string]int64{}
	clients := map[string]*client{}
	if _, err := e.pool.Exec(e.ctx, `UPDATE users SET email='Ana@example.com' WHERE username='admin'`); err != nil {
		t.Fatal(err)
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	for name, mail := range map[string]string{"ana-sso": "ana@Example.com", "bob": "bob@example.com"} {
		ids[name] = addUser(t, e, name, "admin")
		if _, err := e.pool.Exec(e.ctx, `UPDATE users SET email=$2, created_at=now()-interval '1 day' WHERE id=$1`, ids[name], mail); err != nil {
			t.Fatal(err)
		}
		clients[name] = newClient(t, e)
		clients[name].login(name, pw)
	}
	ana2, bob := clients["ana-sso"], clients["bob"]
	setBob := func(off bool) {
		t.Helper()
		if _, err := e.pool.Exec(e.ctx, `UPDATE users SET disabled=$2 WHERE id=$1`, ids["bob"], off); err != nil {
			t.Fatal(err)
		}
	}

	// Two accounts of one person do not make four eyes.
	setBob(true)
	if _, loc, _ := admin.do("POST", "/settings/four-eyes", url.Values{"four_eyes": {"on"}}); !strings.Contains(unflash(loc), "different email addresses") {
		t.Errorf("four eyes with one person: %s", loc)
	}
	setBob(false)
	if _, loc, _ := admin.do("POST", "/settings/four-eyes", url.Values{"four_eyes": {"on"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("four eyes: %s", loc)
	}

	// Her request waits for somebody else.
	viewer := addUser(t, e, "vera", "viewer")
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/users/%d/delete", viewer), url.Values{}); !strings.Contains(loc, "msg=Waiting") {
		t.Fatalf("not held: %s", loc)
	}
	var req int64
	if err := e.pool.QueryRow(e.ctx, `SELECT max(id) FROM approvals WHERE status='pending'`).Scan(&req); err != nil {
		t.Fatal(err)
	}
	for _, what := range []string{"approve", "reject"} {
		if _, loc, _ := ana2.do("POST", fmt.Sprintf("/approvals/%d/%s", req, what), url.Values{"reauth_password": {pw}}); !strings.Contains(unflash(loc), "same email address") {
			t.Errorf("%s by the requester's other account: %s", what, loc)
		}
	}
	if _, _, page := ana2.do("GET", "/approvals", nil); strings.Contains(page, fmt.Sprintf("/approvals/%d/approve", req)) || !strings.Contains(page, "both count as one person") {
		t.Error("the page does not say why she cannot decide")
	}

	// Bob is the only other person: he cannot go, nor take her address.
	for what, form := range map[string]url.Values{
		"lowered":     {"role": {"viewer"}, "email": {"bob@example.com"}},
		"disabled":    {"role": {"admin"}, "email": {"bob@example.com"}, "disabled": {"on"}},
		"her address": {"role": {"admin"}, "email": {"ANA@example.com"}},
	} {
		form.Set("reauth_password", "admin-pass-123")
		if _, loc, _ := admin.do("POST", fmt.Sprintf("/users/%d", ids["bob"]), form); !strings.Contains(unflash(loc), "different email addresses") {
			t.Errorf("%s: %s", what, loc)
		}
	}
	if _, loc, _ := bob.do("POST", fmt.Sprintf("/approvals/%d/approve", req), url.Values{"reauth_password": {pw}}); !strings.Contains(loc, "msg=") {
		t.Errorf("approved by another person: %s", loc)
	}

	// All share one address, as before the update: entering their own is
	// allowed, one after the other.
	if _, err := e.pool.Exec(e.ctx, `UPDATE users SET email='it@example.com' WHERE role='admin'`); err != nil {
		t.Fatal(err)
	}
	if _, _, page := admin.do("GET", "/settings/security", nil); !strings.Contains(page, "different email addresses") {
		t.Error("the settings page does not warn")
	}
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/users/%d", ids["bob"]), url.Values{"role": {"admin"}, "email": {"bob@example.com"}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "msg=") {
		t.Errorf("own address refused: %s", loc)
	}
	// Accounts without an address are people of their own, as always.
	if _, err := e.pool.Exec(e.ctx, `UPDATE users SET email='' WHERE role='admin'`); err != nil {
		t.Fatal(err)
	}
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/users/%d", ids["bob"]), url.Values{"role": {"viewer"}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "msg=") {
		t.Errorf("three accounts without an address: %s", loc)
	}
}

// The address counts as it was when the request was made, too: changing one of
// the two between request and approval does not make two people of one.
func TestAddressChangedAfterRequest(t *testing.T) {
	e := setup(t)
	const pw = "correct-horse-9"
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := e.pool.Exec(e.ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	ana2, dir := addUser(t, e, "ana2", "admin"), addUser(t, e, "dora", "admin")
	addUser(t, e, "bob", "admin")
	exec(`UPDATE users SET created_at=now()-interval '1 day', email=username || '@example.com'`)
	exec(`UPDATE users SET email='ana@example.com' WHERE username IN ('admin', 'ana2')`)
	exec(`UPDATE users SET source='ldap' WHERE id=$1`, dir)
	admin, second, other := newClient(t, e), newClient(t, e), newClient(t, e)
	admin.login("admin", "admin-pass-123")
	second.login("ana2", pw)
	other.login("bob", pw)
	if err := e.store.SetSetting(e.ctx, "four_eyes", true); err != nil {
		t.Fatal(err)
	}
	approve := func(c *client, id int64) string {
		_, loc, _ := c.do("POST", fmt.Sprintf("/approvals/%d/approve", id), url.Values{"reauth_password": {pw}})
		return unflash(loc)
	}
	// address changes one; Bob approves it when it waits for that.
	address := func(id int64, mail string) string {
		t.Helper()
		_, loc, _ := admin.do("POST", fmt.Sprintf("/users/%d", id), url.Values{"role": {"admin"}, "email": {mail}, "reauth_password": {"admin-pass-123"}})
		if strings.Contains(loc, "msg=Waiting") {
			return approve(other, int64(e.count(t, `SELECT id FROM approvals WHERE status='pending' AND action='user.email'`)))
		}
		return unflash(loc)
	}
	request := func() int64 {
		t.Helper()
		id := addUser(t, e, fmt.Sprintf("v%d", e.count(t, `SELECT count(*) FROM users`)), "viewer")
		if _, loc, _ := admin.do("POST", fmt.Sprintf("/users/%d/delete", id), url.Values{}); !strings.Contains(loc, "msg=Waiting") {
			t.Fatalf("not held: %s", loc)
		}
		return int64(e.count(t, `SELECT max(id) FROM approvals`))
	}
	self := int64(e.count(t, `SELECT id FROM users WHERE username='admin'`))

	// The requester's own address changes.
	req := request()
	if msg := address(self, "someone@example.com"); !strings.Contains(msg, "carried out") {
		t.Fatalf("own address: %s", msg)
	}
	if msg := approve(second, req); !strings.Contains(msg, "same email address") {
		t.Errorf("the requester's address changed after the request: %s", msg)
	}
	// The approver's address changes.
	exec(`UPDATE users SET email='ana@example.com' WHERE id=$1`, self)
	if msg := address(ana2, "someone@example.com"); !strings.Contains(msg, "carried out") {
		t.Fatalf("second address: %s", msg)
	}
	if msg := approve(second, req); !strings.Contains(msg, "changed after this request") {
		t.Errorf("the approver's address changed after the request: %s", msg)
	}
	if _, _, page := second.do("GET", "/approvals", nil); strings.Contains(page, fmt.Sprintf("/approvals/%d/approve", req)) || !strings.Contains(page, "was changed after this request") {
		t.Error("the page does not say why the account cannot decide")
	}
	if msg := approve(other, req); !strings.Contains(msg, "carried out") {
		t.Errorf("another person: %s", msg)
	}
	// A request made after the change can be decided, and a new name alone or
	// another spelling of the address is no change.
	exec(`UPDATE users SET email_changed_at=email_changed_at-interval '1 second'`)
	req = request()
	if msg := address(ana2, "Someone@example.com"); !strings.Contains(msg, "User saved") {
		t.Fatalf("spelling: %s", msg)
	}
	if msg := approve(second, req); !strings.Contains(msg, "carried out") {
		t.Errorf("request after the change: %s", msg)
	}

	// The directory owns the address of its accounts.
	if msg := address(dir, "thief@example.com"); !strings.Contains(msg, "comes from the directory") {
		t.Errorf("address of a directory account: %s", msg)
	}
	if msg := address(dir, "dora@example.com"); !strings.Contains(msg, "User saved") {
		t.Errorf("directory account with its address: %s", msg)
	}
}

// A person can often change the address at the identity provider themselves:
// the console takes it over at the next sign-in, and that counts as a change
// like one on the user page.
func TestAddressChangedInTheDirectory(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	changed := func() (yes bool) {
		t.Helper()
		if err := e.pool.QueryRow(ctx, `SELECT email_changed_at IS NOT NULL FROM users WHERE username='ana'`).Scan(&yes); err != nil {
			t.Fatal(err)
		}
		return yes
	}
	for _, c := range []struct {
		email string
		want  bool
	}{{"", false}, {"ana@example.com", false}, {"Ana@Example.com ", false}, {"other@example.com", true}} {
		if err := e.store.DirectorySignIn(ctx, "sso", "oidc:x:1", "ana", c.email, "admin"); err != nil {
			t.Fatal(err)
		}
		if got := changed(); got != c.want {
			t.Errorf("after a sign-in with %q: changed %v", c.email, got)
		}
	}
}
