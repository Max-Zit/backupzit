package server_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
)

// A stolen session could add a VMware host of its own and restore whole VMs to
// it: adding one asks for the password like adding storage.
func TestVMwareHostNeedsConfirmation(t *testing.T) {
	e := setup(t)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	form := url.Values{"address": {"127.0.0.1:1"}, "username": {"root"}, "password": {"x"}}
	for _, pw := range []string{"", "wrong"} {
		form.Set("reauth_password", pw)
		if _, loc, _ := admin.do("POST", "/vmware", form); !strings.Contains(loc, "err=") || strings.Contains(unflash(loc), "127.0.0.1") {
			t.Errorf("password %q: %s", pw, unflash(loc))
		}
	}
	form.Set("reauth_password", "admin-pass-123")
	if _, loc, _ := admin.do("POST", "/vmware", form); !strings.Contains(unflash(loc), "cannot connect to 127.0.0.1") {
		t.Errorf("confirmed: %s", unflash(loc))
	}
	if _, _, page := admin.do("GET", "/agents", nil); !strings.Contains(page, `action="/vmware"`) || !strings.Contains(page[strings.Index(page, `action="/vmware"`):], `name="reauth_password"`) {
		t.Error("the form does not ask for the password")
	}
}

// A decided request keeps no password hash.
func TestDecidedRequestsKeepNoHash(t *testing.T) {
	e := setup(t)
	const pw = "correct-horse-9"
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {"admin2"}, "role": {"admin"}, "password": {pw}, "password2": {pw}})
	admin2 := newClient(t, e)
	if !admin2.login("admin2", pw) {
		t.Fatal("login admin2")
	}
	if _, loc, _ := admin.do("POST", "/settings/four-eyes", url.Values{"four_eyes": {"on"}}); !strings.Contains(loc, "msg=") {
		t.Fatal(loc)
	}
	row := func(action string) (id int64, status, payload string) {
		if err := e.pool.QueryRow(e.ctx, `SELECT id, status, payload::text FROM approvals WHERE action=$1 ORDER BY id DESC LIMIT 1`, action).Scan(&id, &status, &payload); err != nil {
			t.Fatal(action, err)
		}
		return
	}
	admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {"admin3"}, "role": {"admin"}, "password": {pw}, "password2": {pw}})
	id, _, payload := row("user.create")
	if !strings.Contains(payload, "$2a$") {
		t.Fatalf("the waiting request has no hash: %s", payload)
	}
	if _, loc, _ := admin2.do("POST", fmt.Sprintf("/approvals/%d/approve", id), url.Values{"reauth_password": {pw}}); !strings.Contains(loc, "msg=Approved") {
		t.Fatalf("approve: %s", unflash(loc))
	}
	if _, status, payload := row("user.create"); status != "approved" || strings.Contains(payload, "$2a$") {
		t.Errorf("created user: %s %s", status, payload)
	}
	admin3 := newClient(t, e)
	if !admin3.login("admin3", pw) {
		t.Error("the approved user cannot sign in")
	}
	var uid int64
	e.pool.QueryRow(e.ctx, `SELECT id FROM users WHERE username='admin3'`).Scan(&uid)
	admin.do("POST", fmt.Sprintf("/users/%d/password", uid), url.Values{"reauth_password": {"admin-pass-123"}, "password": {"other-horse-10"}, "password2": {"other-horse-10"}})
	id, _, _ = row("user.password")
	admin2.do("POST", fmt.Sprintf("/approvals/%d/approve", id), url.Values{"reauth_password": {pw}})
	if _, status, payload := row("user.password"); status != "approved" || strings.Contains(payload, "$2a$") {
		t.Errorf("new password: %s %s", status, payload)
	}
	if !newClient(t, e).login("admin3", "other-horse-10") {
		t.Error("the approved password does not work")
	}
}
