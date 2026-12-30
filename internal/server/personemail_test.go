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
