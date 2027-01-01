package server_test

import (
	"net/url"
	"strings"
	"testing"
)

// 0.70 review C1: installing an agent from the console hands the machine a
// fresh enrollment code, so it asks for the password or 2FA code first,
// like creating an enrollment code: a stolen session alone cannot do it.
func TestDeployNeedsConfirmation(t *testing.T) {
	e := setup(t)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	form := url.Values{"os": {"linux"}, "host": {"127.0.0.1"}, "port": {"1"}, "user": {"root"}, "password": {"x"}}
	_, loc, _ := admin.do("POST", "/agents/install", form)
	if !strings.Contains(loc, "err=") || !strings.Contains(loc, "password") {
		t.Fatalf("install without confirmation: %s", loc)
	}
	form.Set("reauth_password", "wrong-password-1")
	if _, loc, _ = admin.do("POST", "/agents/install", form); !strings.Contains(loc, "err=") || !strings.Contains(loc, "password") {
		t.Fatalf("install with a wrong password: %s", loc)
	}
	// With the password it goes on (and fails later: nothing listens there).
	form.Set("reauth_password", "admin-pass-123")
	if _, loc, _ = admin.do("POST", "/agents/install", form); strings.Contains(loc, "password+to+confirm") {
		t.Fatalf("install with the password still asks for it: %s", loc)
	}
	if _, _, page := admin.do("GET", "/agents/new", nil); !strings.Contains(page, `name="reauth_password"`) {
		t.Error("the install form has no confirmation field")
	}
}
