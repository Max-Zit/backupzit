package server_test

import (
	"context"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// A client that hangs up at once must not switch off the list of allowed
// addresses or the required second factor for everybody.
func TestAbortedRequestKeepsProtection(t *testing.T) {
	e := setup(t)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	if err := e.store.SetSetting(e.ctx, "web_access", map[string]any{"allow": []string{"10.0.0.0/8"}}); err != nil {
		t.Fatal(err)
	}
	if _, loc, _ := admin.do("POST", "/settings/sessions", url.Values{"lifetime_hours": {"12"}, "idle_minutes": {"5"}, "require_2fa": {"admins"}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "msg=") {
		t.Fatal(loc)
	}
	h := e.srv.Handler()
	get := func(ctx context.Context) int {
		r := httptest.NewRequest("GET", "/login", nil).WithContext(ctx)
		r.RemoteAddr = "203.0.113.9:5555"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	e.srv.ForgetProtectionForTest()
	gone, cancel := context.WithCancel(e.ctx)
	cancel()
	_ = get(gone)
	if c := get(e.ctx); c != 404 {
		t.Errorf("an address that is not allowed gets %d after an aborted request", c)
	}
	e.srv.ForgetProtectionForTest()
	if x := e.srv.SessionSettingsForTest(gone); x.Require2FA != "admins" || x.IdleMinutes != 5 {
		t.Errorf("session rules after an aborted request: %+v", x)
	}
}
