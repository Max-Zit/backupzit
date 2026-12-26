package server_test

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/server"
)

// Security review B1: changing your own password deletes your API tokens;
// turning off your own two-factor sign-in ends your other sessions; an
// administrator's 2FA reset signs the user out and deletes their tokens.
func TestPasswordAnd2FAChangesRevoke(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	admin.pw = "admin-pass-123"
	opID, err := e.store.CreateUser(ctx, server.User{Username: "op1", DisplayName: "Op", Role: "operator"}, "operator-pass-123")
	if err != nil {
		t.Fatal(err)
	}

	// Own password change.
	op := newClient(t, e)
	op.login("op1", "operator-pass-123")
	op.pw = "operator-pass-123"
	tok := apiToken(t, op, "operator")
	if code, _ := apiCall(t, e, tok, "GET", "/api/v1/agents"); code != http.StatusOK {
		t.Fatalf("token before: %d", code)
	}
	op.do("POST", "/account/password", url.Values{"current": {"operator-pass-123"}, "password": {"operator-pass-456"}, "password2": {"operator-pass-456"}})
	if code, _ := apiCall(t, e, tok, "GET", "/api/v1/agents"); code != http.StatusUnauthorized {
		t.Errorf("token after own password change: %d", code)
	}

	// Own 2FA off: the other session ends, this one stays.
	op = newClient(t, e)
	if !op.login("op1", "operator-pass-456") {
		t.Fatal("login with the new password")
	}
	op.pw = "operator-pass-456"
	_, _, page := op.do("GET", "/account/2fa", nil)
	m := regexp.MustCompile(`<code class="secret">([A-Z2-7 ]+)</code>`).FindStringSubmatch(page)
	if m == nil {
		t.Fatal("no secret on the setup page")
	}
	secret := strings.ReplaceAll(m[1], " ", "")
	now := time.Now()
	clock := now
	server.SetClock(e.srv, func() time.Time { return clock })
	if code, _, _ := op.do("POST", "/account/2fa/enable", url.Values{"setup": {setupOf(page)}, "code": {server.TOTPCodeForTest(secret, now)}, "password": {"operator-pass-456"}}); code != 200 {
		t.Fatalf("enable 2FA: %d", code)
	}
	clock = now.Add(30 * time.Second)
	other := newClient(t, e)
	other.do("POST", "/login", url.Values{"username": {"op1"}, "password": {"operator-pass-456"}})
	other.do("POST", "/login/2fa", url.Values{"code": {server.TOTPCodeForTest(secret, now.Add(30*time.Second))}})
	if code, _, _ := other.do("GET", "/account", nil); code != 200 {
		t.Fatalf("second session: %d", code)
	}
	clock = now.Add(60 * time.Second)
	op.do("POST", "/account/2fa/disable", url.Values{"password": {"operator-pass-456"}, "code": {server.TOTPCodeForTest(secret, now.Add(60*time.Second))}})
	if code, _, _ := op.do("GET", "/account", nil); code != 200 {
		t.Errorf("own session after turning 2FA off: %d", code)
	}
	if code, loc, _ := other.do("GET", "/account", nil); code != http.StatusSeeOther || loc != "/login?next=%2Faccount" {
		t.Errorf("other session after turning 2FA off: %d %s", code, loc)
	}

	// Admin reset: signed out, tokens gone.
	_, _, page = op.do("GET", "/account/2fa", nil)
	m = regexp.MustCompile(`<code class="secret">([A-Z2-7 ]+)</code>`).FindStringSubmatch(page)
	if m == nil {
		t.Fatal("no secret on the second setup page")
	}
	secret = strings.ReplaceAll(m[1], " ", "")
	clock = now.Add(90 * time.Second)
	if code, _, _ := op.do("POST", "/account/2fa/enable", url.Values{"setup": {setupOf(page)}, "code": {server.TOTPCodeForTest(secret, clock)}, "password": {"operator-pass-456"}}); code != 200 {
		t.Fatalf("enable 2FA again: %d", code)
	}
	clock = now.Add(120 * time.Second)
	_, _, body := op.do("POST", "/account/tokens", url.Values{"name": {"after 2fa"}, "role": {"operator"}, "days": {"30"}, "reauth_code": {server.TOTPCodeForTest(secret, clock)}})
	tm := regexp.MustCompile(`<pre id="newtok">(bzt_[A-Za-z0-9_-]+)</pre>`).FindStringSubmatch(body)
	if tm == nil {
		t.Fatal("token with 2FA")
	}
	tok = tm[1]
	admin.do("POST", fmt.Sprintf("/users/%d/2fa-reset", opID), url.Values{"reauth_password": {"admin-pass-123"}})
	if code, _ := apiCall(t, e, tok, "GET", "/api/v1/agents"); code != http.StatusUnauthorized {
		t.Errorf("token after admin 2FA reset: %d", code)
	}
	if code, loc, _ := op.do("GET", "/account", nil); code != http.StatusSeeOther || loc != "/login?next=%2Faccount" {
		t.Errorf("session after admin 2FA reset: %d %s", code, loc)
	}
}
