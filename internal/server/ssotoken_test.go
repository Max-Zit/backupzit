package server_test

import (
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/server"
)

// 0.82: the API tokens of a single sign-on user stop after 90 days without
// a sign-in, start again with the next one, and nobody else's stop.
func TestSSOTokensStopWithoutSignIn(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	// Single sign-on off: nobody vouches for the accounts, their tokens rest.
	if err := e.store.SetSetting(ctx, "sso", server.SSOSettings{Protocol: "oidc"}); err != nil {
		t.Fatal(err)
	}
	mk := func(name, source string) (int64, string) {
		t.Helper()
		var id int64
		if err := e.pool.QueryRow(ctx, `INSERT INTO users(username, password_hash, role, source, created_at, last_login_at) VALUES($1,'!',  'operator',$2, now()-interval '400 days', now()) RETURNING id`, name, source).Scan(&id); err != nil {
			t.Fatal(err)
		}
		tok, err := e.store.CreateAPIToken(ctx, server.User{ID: id, Username: name, Role: "operator", Source: source}, name+"-script", "viewer", 365)
		if err != nil {
			t.Fatal(err)
		}
		return id, tok
	}
	alice, aliceTok := mk("alice", "sso")
	bob, bobTok := mk("bob", "local")
	seen := func(id int64, days int) {
		t.Helper()
		if _, err := e.pool.Exec(ctx, `UPDATE users SET last_login_at=now()-make_interval(days => $2) WHERE id=$1`, id, days); err != nil {
			t.Fatal(err)
		}
	}
	call := func(tok string) (int, string) { return apiCall(t, e, tok, "GET", "/api/v1/status") }
	want := func(tok string, code int, when string) {
		t.Helper()
		if got, body := call(tok); got != code {
			t.Fatalf("%s: %d %s, want %d", when, got, body, code)
		}
	}
	dashboard := func() string {
		_, _, body := admin.do("GET", "/", nil)
		return html.UnescapeString(body)
	}

	// Right after the update nothing stops, however long ago the sign-in was.
	seen(alice, 200)
	want(aliceTok, 200, "just updated")
	if strings.Contains(dashboard(), "API token alice-script") {
		t.Error("the dashboard warns 90 days ahead")
	}
	if _, err := e.pool.Exec(ctx, `UPDATE settings SET value=to_jsonb(now()-interval '300 days') WHERE key='sso_token_since'`); err != nil {
		t.Fatal(err)
	}

	seen(alice, 80)
	want(aliceTok, 200, "80 days")
	if d := dashboard(); !strings.Contains(d, "API token alice-script") || !strings.Contains(d, "stops in 10 days unless its owner alice signs in") {
		t.Error("the dashboard does not warn before the token stops")
	}
	seen(alice, 91)
	seen(bob, 390)
	for range 12 { // more than the failed sign-ins that block an address
		code, body := call(aliceTok)
		if code != http.StatusUnauthorized || !strings.Contains(body, "has not signed in") {
			t.Fatalf("91 days: %d %s", code, body)
		}
	}
	want(bobTok, 200, "a local user's token, from the same address")
	if d := dashboard(); !strings.Contains(d, "stopped: its owner alice has not signed in since") || strings.Contains(d, "bob-script") {
		t.Error("the dashboard does not show the stopped token")
	}
	if _, _, body := admin.do("GET", "/users", nil); !strings.Contains(body, "The token works again after the next sign-in.") {
		t.Error("the list of tokens does not show it as stopped")
	}
	seen(alice, 0) // signed in again
	want(aliceTok, 200, "after the next sign-in")

	if err := e.store.SetSetting(ctx, "sso", server.SSOSettings{}); err != nil {
		t.Fatal(err)
	}
	if code, body := call(aliceTok); code != http.StatusUnauthorized || !strings.Contains(body, "single sign-on is turned off") {
		t.Errorf("single sign-on off: %d %s", code, body)
	}
	want(bobTok, 200, "a local user's token, single sign-on off")
	if err := e.store.SetSetting(ctx, "sso", server.SSOSettings{Protocol: "oidc"}); err != nil {
		t.Fatal(err)
	}

	// The setting: other days, off, kept by a form without the field.
	set := func(days string) string {
		f := url.Values{"lifetime_hours": {"12"}, "idle_minutes": {"60"}, "reauth_password": {"admin-pass-123"}}
		if days != "" {
			f.Set("sso_token_days", days)
		}
		_, loc, _ := admin.do("POST", "/settings/sessions", f)
		return loc
	}
	for _, bad := range []string{"1", "6", "366", "-1", "x"} {
		if loc := set(bad); !strings.Contains(loc, "err=") {
			t.Errorf("%s days accepted", bad)
		}
	}
	seen(alice, 40)
	want(aliceTok, 200, "40 days of 90")
	if loc := set("30"); !strings.Contains(loc, "msg=") {
		t.Fatal(loc)
	}
	want(aliceTok, 401, "40 days of 30")
	set("")
	want(aliceTok, 401, "a form without the field")
	set("0")
	want(aliceTok, 200, "switched off")
	if _, _, body := admin.do("GET", "/settings/security", nil); !strings.Contains(body, `name="sso_token_days" min="0" max="365" value="0"`) {
		t.Error("the settings page does not show it as off")
	}
	// Settings saved before 0.82 have no such field: the default applies.
	if err := e.store.SetSetting(ctx, "sessions", map[string]any{"lifetime_hours": 12, "idle_minutes": 60}); err != nil {
		t.Fatal(err)
	}
	var x server.SessionSettings
	x.SSOTokenDays = 90
	if err := e.store.GetSetting(ctx, "sessions", &x); err != nil || x.SSOTokenDays != 90 {
		t.Errorf("old settings: %d %v", x.SSOTokenDays, err)
	}
}

// Another identity provider, or single sign-on switched off and on again, stops
// the tokens from before until their owner signs in with the present one.
func TestSSOTokensStopWithProvider(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	first := server.SSOSettings{Protocol: "oidc", Issuer: "https://one.example", ClientID: "a"}
	if err := e.store.SaveSSO(ctx, first); err != nil {
		t.Fatal(err)
	}
	toks := map[string]string{}
	for _, src := range []string{"sso", "local"} {
		id := addUser(t, e, src, "viewer")
		if _, err := e.pool.Exec(ctx, `UPDATE users SET source=$2, last_login_at=now() WHERE id=$1`, id, src); err != nil {
			t.Fatal(err)
		}
		u, err := e.store.GetUser(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if toks[src], err = e.store.CreateAPIToken(ctx, u, "tool", "viewer", 30); err != nil {
			t.Fatal(err)
		}
	}
	works := func(when string, want bool) {
		t.Helper()
		if code, body := apiCall(t, e, toks["sso"], "GET", "/api/v1/status"); (code == 200) != want {
			t.Errorf("%s: %d %s", when, code, body)
		}
		if code, _ := apiCall(t, e, toks["local"], "GET", "/api/v1/status"); code != 200 {
			t.Errorf("%s: local account: %d", when, code)
		}
	}
	signIn := func() {
		t.Helper()
		if _, err := e.pool.Exec(ctx, `UPDATE users SET last_login_at=now() WHERE username='sso'`); err != nil {
			t.Fatal(err)
		}
	}
	save := func(c server.SSOSettings) {
		t.Helper()
		if err := e.store.SaveSSO(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	works("first provider", true)
	same := first
	same.ClientID, same.AdminGroup = "b", "admins"
	save(same)
	works("same provider", true)
	second := first
	second.Issuer = "https://two.example"
	before := time.Now().Add(-time.Hour)
	save(second)
	works("another provider", false)
	r := httptest.NewRequest("GET", "/", nil)
	if got := e.srv.SSOSavedMsg(r, before); !strings.Contains(got, "sign in again: 1.") {
		t.Errorf("message: %s", got)
	}
	if got := e.srv.SSOSavedMsg(r, time.Now().Add(time.Hour)); got != "Saved." {
		t.Errorf("message without a change: %s", got)
	}
	if got := strings.Join(e.srv.TokenStops(ctx), "|"); !strings.Contains(got, "uses another identity provider since") || strings.Contains(got, "has not signed in since") {
		t.Errorf("needs attention: %s", got)
	}
	signIn()
	works("signed in there", true)
	save(server.SSOSettings{})
	works("off", false)
	save(first)
	works("on again with the other one", false)
	signIn()
	works("signed in again", true)
}
