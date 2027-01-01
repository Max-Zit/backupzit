package server_test

import (
	"net/url"
	"strings"
	"testing"
)

// A session alone switches no protection off (0.87 review).
func TestWeakerProtectionNeedsPassword(t *testing.T) {
	e := setup(t)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	tests := func(change url.Values) string {
		f := url.Values{"enabled": {"on"}, "every": {"weekly"}, "files": {"10"}, "max_mb": {"100"}, "blocks": {"100"}, "boot_minutes": {"5"}, "check_every": {"monthly"}}
		for k, v := range change {
			f[k] = v
		}
		_, loc, _ := admin.do("POST", "/settings/tests", f)
		return unflash(loc)
	}
	updates := func(f url.Values) string {
		_, loc, _ := admin.do("POST", "/settings/updates", f)
		return unflash(loc)
	}
	pw := []string{"admin-pass-123"}
	for name, got := range map[string]string{
		"no change":            tests(nil),
		"more files":           tests(url.Values{"files": {"20"}}),
		"notices stay on":      updates(url.Values{"notify": {"on"}, "auto_agents": {"on"}}),
		"tests off, confirmed": tests(url.Values{"enabled": nil, "reauth_password": pw}),
		"tests on again":       tests(nil),
	} {
		if strings.Contains(got, "password") {
			t.Errorf("%s: %s", name, got)
		}
	}
	tests(nil) // the map above has no order
	for name, got := range map[string]string{
		"tests off":        tests(url.Values{"enabled": nil}),
		"tests less often": tests(url.Values{"every": {"monthly"}}),
		"checks off":       tests(url.Values{"check_every": {"off"}}),
		"checks rarer":     tests(url.Values{"check_every": {"quarterly"}}),
		"notices off":      updates(url.Values{"auto_agents": {"on"}}),
		"agents by hand":   updates(url.Values{"notify": {"on"}}),
		"other source":     updates(url.Values{"notify": {"on"}, "auto_agents": {"on"}, "source": {"https://example.com/x"}}),
	} {
		if !strings.Contains(got, "password") {
			t.Errorf("%s without a password: %s", name, got)
		}
	}
}

// Turning single sign-on or LDAP off ends the sessions of its accounts.
func TestDirectoryOffEndsSessions(t *testing.T) {
	e := setup(t)
	for _, src := range []string{"sso", "ldap", "local"} {
		if _, err := e.pool.Exec(e.ctx, `WITH u AS (INSERT INTO users(username, password_hash, role, source) VALUES($1,'x','admin',$1) RETURNING id)
			INSERT INTO sessions(token_hash, user_id, expires_at) SELECT decode(md5($1),'hex'), id, now()+interval '1 day' FROM u`, src); err != nil {
			t.Fatal(err)
		}
	}
	left := func() string {
		var s string
		if err := e.pool.QueryRow(e.ctx, `SELECT COALESCE(string_agg(u.username, ',' ORDER BY u.username),'') FROM sessions s JOIN users u ON u.id=s.user_id`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if err := e.store.EndDirectorySessions(e.ctx, "sso"); err != nil {
		t.Fatal(err)
	}
	if got := left(); got != "ldap,local" {
		t.Errorf("sessions left: %s", got)
	}
}
