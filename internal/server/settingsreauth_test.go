package server_test

import (
	"net/url"
	"strings"
	"testing"
)

// M-41: the settings that guard the console itself (sign-in lifetime and the
// two-factor requirement, brute-force limits, who may reach the web console,
// the audit log copy) change only when the signed-in user proves who they are
// again: a stolen browser session alone must not switch them off.
func TestSecuritySettingsNeedReauth(t *testing.T) {
	e := setup(t)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")

	cases := []struct {
		name, path string
		form       url.Values
		mark       string // appears on the settings page once the change is saved
	}{
		{"sessions", "/settings/sessions", url.Values{"lifetime_hours": {"7"}, "idle_minutes": {"0"}, "require_2fa": {""}},
			`name="lifetime_hours" min="1" max="2160" value="7"`},
		{"login protection", "/settings/login-protection", url.Values{"max_attempts": {"77"}, "window_minutes": {"15"}, "block_minutes": {"30"}, "max_user_attempts": {"99"}},
			`name="max_attempts" min="3" max="100" value="77"`},
		{"web access", "/settings/web-access", url.Values{"allow": {"127.0.0.1\n203.0.113.9"}},
			"203.0.113.9"},
		{"audit syslog", "/settings/audit-syslog", url.Values{"address": {"siem.example.invalid:6514"}, "protocol": {"tls"}},
			"siem.example.invalid:6514"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Without the password, and with a wrong one: refused, nothing saved.
			for _, pw := range []string{"", "not-the-password"} {
				form := url.Values{}
				for k, v := range c.form {
					form[k] = v
				}
				if pw != "" {
					form.Set("reauth_password", pw)
				}
				_, loc, _ := admin.do("POST", c.path, form)
				if !strings.Contains(loc, "err=") {
					t.Fatalf("password %q: %s, want an error", pw, loc)
				}
				if _, _, body := admin.do("GET", "/settings/security", nil); strings.Contains(body, c.mark) {
					t.Fatalf("password %q: the change was saved", pw)
				}
			}
		})
	}
}
