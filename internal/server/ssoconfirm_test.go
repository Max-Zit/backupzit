package server_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/crewjam/saml"

	"github.com/max-zit/backupzit/internal/server"
)

// addViaSSO tries something that needs a confirmation and tells whether it
// was carried out.
func addViaSSO(c *client, name string) (bool, string) {
	_, loc, _ := c.do("POST", "/users", url.Values{"username": {name}, "role": {"viewer"}, "password": {"correct-horse-9"}, "password2": {"correct-horse-9"}})
	return strings.Contains(loc, "msg=User"), loc
}

// A single sign-on user confirms by signing in at the provider again, started
// from the console. An ordinary sign-in, one the provider answered from an
// earlier one and one of another person confirm nothing.
func TestSSOConfirmationOIDC(t *testing.T) {
	e := setup(t)
	idp := newFakeOIDC(t, "bz-admins")
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	if _, loc, _ := admin.do("POST", "/settings/sso", url.Values{"reauth_password": {"admin-pass-123"}, "protocol": {"oidc"}, "issuer": {idp.ts.URL}, "client_id": {"console"}, "client_secret": {"s3cret"},
		"ca_cert": {idp.caPEM()}, "admin_group": {"bz-admins"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("SSO settings: %s", loc)
	}
	alice := newClient(t, e)
	auth, status, loc, body := idp.visit(t, alice, "/login/sso")
	if ssoLanding(t, status, loc, body) != "/" || auth.Query().Has("prompt") || auth.Query().Has("max_age") {
		t.Fatalf("ordinary sign-in: %d %s", status, auth)
	}
	if ok, _ := addViaSSO(alice, "u1"); ok {
		t.Fatal("an ordinary sign-in confirmed a change")
	}
	// The pages offer the confirmation; the 2FA page shows no key before it.
	if _, _, page := alice.do("GET", "/users/new", nil); !strings.Contains(page, `href="/account/confirm?next=%2Fusers%2Fnew" target="_blank" rel="noopener"`) {
		t.Error("the users page offers no confirmation in a new tab")
	}
	if _, _, page := alice.do("GET", "/account/2fa", nil); !strings.Contains(page, "/account/confirm?next=") || strings.Contains(page, `name="setup"`) {
		t.Error("two-factor set-up without a confirmation")
	}
	const start = "/account/confirm?next=%2Fusers%3Fa%3Db"
	refused := func(what string) {
		t.Helper()
		if _, err := e.pool.Exec(e.ctx, `UPDATE sessions SET confirmed_at=NULL`); err != nil {
			t.Fatal(err)
		}
		_, status, _, body := idp.visit(t, alice, start)
		if status != http.StatusForbidden || !strings.Contains(body, "Not confirmed") || !strings.Contains(body, `href="/users?a=b"`) {
			t.Errorf("%s: %d %.300s", what, status, body)
		}
		if ok, _ := addViaSSO(alice, "u2"); ok {
			t.Errorf("%s confirmed a change", what)
		}
	}
	set := func(sub, name string, authAt any) {
		idp.mu.Lock()
		defer idp.mu.Unlock()
		idp.sub, idp.name, idp.authAt = sub, name, authAt
	}
	const noTime = "does not tell the console when somebody signed in"
	notice := func(want bool) {
		t.Helper()
		for _, p := range []string{"/settings/security", "/settings/sso"} {
			if _, _, page := admin.do("GET", p, nil); strings.Contains(page, noTime) != want {
				t.Errorf("%s: notice about the time of the sign-in: want %v", p, want)
			}
		}
	}
	notice(false) // not known yet
	set("", "", "nonsense")
	refused("a sign-in time that is none")
	set("u-999", "mallory", nil)
	refused("another person")
	if n := e.count(t, `SELECT count(*) FROM users WHERE username='mallory'`); n != 0 {
		t.Error("the refused confirmation made an account")
	}

	for _, at := range []any{nil, time.Now().Unix()} {
		if _, err := e.pool.Exec(e.ctx, `UPDATE sessions SET confirmed_at=NULL`); err != nil {
			t.Fatal(err)
		}
		set("", "", at)
		auth, status, loc, body = idp.visit(t, alice, start)
		if to := ssoConfirmed(t, status, loc, body); to != "/users?a=b" {
			t.Fatalf("auth_time %v: %d, back to %q", at, status, to)
		}
		if q := auth.Query(); q.Get("prompt") != "login" || q.Get("max_age") != "0" || !strings.Contains(q.Get("claims"), "auth_time") {
			t.Errorf("the provider is not asked for a new sign-in: %s", auth)
		}
		notice(at == nil)
		name := "v1"
		if at != nil {
			name = "v2"
		}
		if ok, loc := addViaSSO(alice, name); !ok {
			t.Errorf("auth_time %v: confirmed, but refused: %s", at, loc)
		}
	}
	if n := e.count(t, `SELECT count(*) FROM sessions WHERE confirmed_at IS NOT NULL`); n != 1 {
		t.Errorf("%d sessions confirmed, want the one", n)
	}
	// The same user in another browser has confirmed nothing.
	other := newClient(t, e)
	idp.visit(t, other, "/login/sso")
	if ok, _ := addViaSSO(other, "u3"); ok {
		t.Error("a confirmation counts in another session")
	}
	// It ends after ten minutes.
	if _, err := e.pool.Exec(e.ctx, `UPDATE sessions SET confirmed_at=confirmed_at-interval '11 minutes'`); err != nil {
		t.Fatal(err)
	}
	if ok, _ := addViaSSO(alice, "u4"); ok {
		t.Error("an old confirmation counts")
	}
	// The provider has told the time before: an answer without it means that
	// the request was changed on the way.
	set("", "", nil)
	refused("a sign-in without its time")
	set("", "", time.Now().Add(-time.Hour).Unix())
	refused("a sign-in the provider remembered")
	notice(false)
	// Another client at the provider starts anew.
	var cfg server.SSOSettings
	if err := e.store.GetSetting(e.ctx, "sso", &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.ClientID = "console2"
	if err := e.store.SetSetting(e.ctx, "sso", cfg); err != nil {
		t.Fatal(err)
	}
	set("", "", nil)
	idp.aud = "console2"
	idp.visit(t, alice, "/login/sso")
	if _, status, loc, body := idp.visit(t, alice, start); ssoConfirmed(t, status, loc, body) == "" {
		t.Errorf("another client without the time: %d %.300s", status, body)
	}

	// The session ends while the user is at the provider.
	_, to, _ := alice.do("GET", start, nil)
	au, _ := url.Parse(to)
	idp.mu.Lock()
	idp.nonce = au.Query().Get("nonce")
	idp.mu.Unlock()
	if _, err := e.pool.Exec(e.ctx, `DELETE FROM sessions`); err != nil {
		t.Fatal(err)
	}
	if status, _, body := alice.do("GET", "/login/sso/callback?code=c1&state="+url.QueryEscape(au.Query().Get("state")), nil); status != http.StatusForbidden || !strings.Contains(body, "session in the console has ended") {
		t.Errorf("ended session: %d %.300s", status, body)
	}
	if n := e.count(t, `SELECT count(*) FROM sessions`); n != 0 {
		t.Error("a confirmation started a session")
	}
	// Without a session it cannot be started, and other accounts need none.
	if _, loc, _ := newClient(t, e).do("GET", start, nil); !strings.HasPrefix(loc, "/login") {
		t.Errorf("started without a session: %s", loc)
	}
}

func TestSSOConfirmationSAML(t *testing.T) {
	e := setup(t)
	idp := newT1IdP(t, e)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	if _, loc, _ := admin.do("POST", "/settings/sso", url.Values{"reauth_password": {"admin-pass-123"}, "protocol": {"saml"},
		"metadata_xml": {idp.metadataXML()}, "default_role": {"admin"}, "username_claim": {"uid"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("save SAML: %s", loc)
	}
	idp.loadSP(admin)
	person := func(name string, at time.Time) *saml.Session {
		return &saml.Session{ID: "s1", NameID: name, UserName: name, CreateTime: at, ExpireTime: time.Now().Add(time.Hour)}
	}
	alice := newClient(t, e)
	doc, relay := idp.answer(alice, person("alice", time.Now()), nil)
	if who := idp.post(alice, doc, relay); who != "alice" {
		t.Fatalf("sign-in: %q", who)
	}
	if idp.request.ForceAuthn != nil {
		t.Error("an ordinary sign-in asks for the password again")
	}
	if ok, _ := addViaSSO(alice, "u1"); ok {
		t.Fatal("an ordinary sign-in confirmed a change")
	}
	idp.start = "/account/confirm"
	for _, c := range []struct {
		what string
		who  *saml.Session
		ok   bool
	}{
		{"a sign-in the provider remembered", person("alice", time.Now().Add(-time.Hour)), false},
		{"another person", person("victim", time.Now()), false},
		{"a new sign-in", person("alice", time.Now()), true},
	} {
		doc, relay := idp.answer(alice, c.who, nil)
		if f := idp.request.ForceAuthn; f == nil || !*f {
			t.Fatal("the provider is not asked for a new sign-in")
		}
		if who := idp.post(alice, doc, relay); (who != "") != c.ok {
			t.Errorf("%s: %q", c.what, who)
		}
		if ok, loc := addViaSSO(alice, "u2"); ok != c.ok {
			t.Errorf("%s: change carried out %v (%s)", c.what, ok, loc)
		}
	}
	// Under another address than the provider knows, the answer would not find
	// this session.
	var c server.SSOSettings
	if err := e.store.GetSetting(e.ctx, "sso", &c); err != nil {
		t.Fatal(err)
	}
	c.SPBaseURL = "https://backup.example.com"
	if err := e.store.SetSetting(e.ctx, "sso", c); err != nil {
		t.Fatal(err)
	}
	if code, loc, body := alice.do("GET", "/account/confirm", nil); code != http.StatusForbidden || loc != "" || !strings.Contains(body, "https://backup.example.com") {
		t.Errorf("under another address: %d %q", code, loc)
	}
}

// Google refuses prompt=login; everywhere else the time is asked for as the
// provider allows it.
func TestSSOConfirmOptions(t *testing.T) {
	ask := func(issuer string, claims bool) url.Values {
		return server.SSOConfirmQuery(server.SSOSettings{Protocol: "oidc", Issuer: issuer}, claims)
	}
	for _, issuer := range []string{"https://accounts.google.com", "https://accounts.google.com/"} {
		if q := ask(issuer, true); q.Get("prompt") != "select_account" || q.Has("max_age") || q.Has("claims") {
			t.Errorf("Google is asked for %v", q)
		}
	}
	for _, claims := range []bool{true, false} {
		if q := ask("https://idp.example.com", claims); q.Get("prompt") != "login" || q.Get("max_age") != "0" || q.Has("claims") != claims {
			t.Errorf("claims parameter %v: %v", claims, q)
		}
	}
}
