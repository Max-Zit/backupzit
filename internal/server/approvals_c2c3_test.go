package server_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
)

// 0.70 review C2 and C3: an approved deletion checks again that two
// administrators remain, nobody approves a request about their own
// account, and resetting the password of a disabled administrator waits
// for approval too.
func TestFourEyesDeletionsAndDisabledApprovers(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	const pw = "correct-horse-9"
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	for _, n := range []string{"a2", "a3", "a4"} {
		if _, loc, _ := admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {n}, "role": {"admin"}, "password": {pw}, "password2": {pw}}); !strings.Contains(loc, "msg=") {
			t.Fatalf("create %s: %s", n, loc)
		}
	}
	if _, loc, _ := admin.do("POST", "/settings/four-eyes", url.Values{"four_eyes": {"on"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("four-eyes on: %s", loc)
	}
	id := func(name string) int64 {
		users, _ := e.store.ListUsers(ctx)
		for _, u := range users {
			if u.Username == name {
				return u.ID
			}
		}
		return 0
	}
	pending := func() int64 {
		var n int64
		e.pool.QueryRow(ctx, `SELECT id FROM approvals WHERE status='pending' ORDER BY id DESC LIMIT 1`).Scan(&n)
		return n
	}
	login := func(name string) *client {
		c := newClient(t, e)
		if !c.login(name, pw) {
			t.Fatalf("login %s", name)
		}
		return c
	}
	a2, a3 := login("a2"), login("a3")

	// a4 is disabled directly (no approval: less rights). Its password reset
	// still waits for approval (C3).
	e.pool.Exec(ctx, `UPDATE users SET disabled=true WHERE username='a4'`)
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/users/%d/password", id("a4")), url.Values{"reauth_password": {"admin-pass-123"}, "password": {"new-horse-99"}, "password2": {"new-horse-99"}}); !strings.Contains(loc, "msg=Waiting") {
		t.Errorf("password reset of a disabled admin not held: %s", loc)
	}

	// admin asks to delete a2; a2 asks to delete admin.
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/users/%d/delete", id("a2")), url.Values{}); !strings.Contains(loc, "msg=Waiting") {
		t.Fatalf("delete a2 not held: %s", loc)
	}
	delA2 := pending()
	if _, loc, _ := a2.do("POST", fmt.Sprintf("/users/%d/delete", id("admin")), url.Values{}); !strings.Contains(loc, "msg=Waiting") {
		t.Fatalf("delete admin not held: %s", loc)
	}
	delAdmin := pending()
	// a2 may not approve its own deletion.
	if _, loc, _ := a2.do("POST", fmt.Sprintf("/approvals/%d/approve", delA2), url.Values{}); !strings.Contains(loc, "err=") {
		t.Errorf("a2 approved its own deletion: %s", loc)
	}
	// a3 approves both: after the first, admin is gone; the second would
	// leave a3 the only enabled administrator.
	if _, loc, _ := a3.do("POST", fmt.Sprintf("/approvals/%d/approve", delAdmin), url.Values{}); !strings.Contains(loc, "msg=") {
		t.Fatalf("approve delete admin: %s", loc)
	}
	a3.do("POST", fmt.Sprintf("/approvals/%d/approve", delA2), url.Values{})
	if id("a2") == 0 {
		t.Error("the approved deletion left only one administrator")
	}
}
