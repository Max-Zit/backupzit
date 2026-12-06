package server_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/server"
)

// B2: with two-factor authentication required, an account without it can
// neither create an API token nor use one it had before.
func TestTokensNeedRequired2FA(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	old := apiToken(t, admin, "admin") // made while 2FA was optional
	if code, _ := apiCall(t, e, old, "GET", "/api/v1/agents"); code != http.StatusOK {
		t.Fatalf("token before the policy: %d", code)
	}
	if _, loc, _ := admin.do("POST", "/settings/sessions", url.Values{"lifetime_hours": {"12"}, "idle_minutes": {"0"}, "require_2fa": {"admins"}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("2FA policy: %s", loc)
	}
	code, body := apiCall(t, e, old, "GET", "/api/v1/agents")
	if code != http.StatusForbidden || !strings.Contains(body, "two-factor") {
		t.Errorf("token of an admin without the required 2FA: %d %s", code, body)
	}
	code2, loc, b2 := admin.do("POST", "/account/tokens", url.Values{"name": {"new"}, "role": {"viewer"}, "days": {"30"}, "reauth_password": {"admin-pass-123"}})
	if !strings.Contains(loc, "/account/2fa") || !strings.Contains(loc, "err=") {
		t.Errorf("token created without the required 2FA: %d %s newtok=%v twofa=%v", code2, loc, strings.Contains(b2, "newtok"), strings.Contains(b2, "set up two-factor"))
	}
	// An operator is not affected by "admins".
	e.store.CreateUser(ctx, server.User{Username: "op1", DisplayName: "Op", Role: "operator"}, "operator-pass-123")
	op := newClient(t, e)
	op.login("op1", "operator-pass-123")
	op.pw = "operator-pass-123"
	tok := apiToken(t, op, "operator")
	if code, _ := apiCall(t, e, tok, "GET", "/api/v1/agents"); code != http.StatusOK {
		t.Errorf("operator token under the admins-only policy: %d", code)
	}
}
