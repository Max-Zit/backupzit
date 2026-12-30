package server_test

import (
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/server"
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

// 0.86: the network, the certificate and whatever silences the emails and
// messages about approvals and failures ask for a confirmation; harmless
// changes of the notifications do not.
func TestNotificationSettingsNeedReauth(t *testing.T) {
	e := setup(t)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	post := func(p string, form url.Values, more ...string) (string, string) {
		f := url.Values{"unconfirmed": {"1"}}
		for k, v := range form {
			f[k] = v
		}
		for i := 0; i < len(more); i += 2 {
			if more[i+1] == "" {
				f.Del(more[i])
			} else {
				f.Set(more[i], more[i+1])
			}
		}
		_, loc, page := admin.do("POST", p, f)
		return loc + " " + unflash(loc), page
	}
	email := func() server.EmailSettings {
		var s server.EmailSettings
		if err := e.store.GetSetting(e.ctx, "email", &s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	mail := url.Values{"action": {"save"}, "enabled": {"on"}, "host": {"mail.example.com"}, "port": {"25"}, "security": {"none"}, "from": {"b@example.com"}, "to": {"a@example.com, b@example.com"}, "on_failure": {"on"}, "on_warning": {"on"}, "daily_report": {"on"}}
	if loc, _ := post("/settings/email", mail); !strings.Contains(loc, "msg=") {
		t.Fatalf("the first set-up asks: %s", loc)
	}
	for _, c := range [][2]string{{"to", "a@example.com"}, {"to", "x@example.net"}, {"enabled", ""}, {"host", "mail.example.net"}, {"port", "26"}, {"security", "starttls"}, {"from", "x@example.com"}, {"username", "x"}, {"on_failure", ""}, {"on_warning", ""}, {"daily_report", ""}} {
		before := email()
		if loc, _ := post("/settings/email", mail, c[0], c[1]); !strings.Contains(loc, "to confirm") || !reflect.DeepEqual(before, email()) {
			t.Errorf("%s=%q: saved without a confirmation: %s", c[0], c[1], loc)
		}
	}
	if loc, _ := post("/settings/email", mail, "to", "B@example.com, a@example.com, c@example.com", "on_success", "on"); !strings.Contains(loc, "msg=") {
		t.Errorf("one more recipient asks: %s", loc)
	}
	if loc, _ := post("/settings/email", mail, "to", "c@example.com", "reauth_password", "admin-pass-123"); !strings.Contains(loc, "msg=") || len(email().To) != 1 {
		t.Errorf("confirmed: %s", loc)
	}

	chat := func() []server.ChatChannel {
		var s server.ChatSettings
		if err := e.store.GetSetting(e.ctx, "chat_channels", &s); err != nil {
			t.Fatal(err)
		}
		return s.Channels
	}
	if loc, _ := post("/settings/chat", url.Values{"action": {"add"}, "name": {"ops"}, "kind": {"webhook"}, "url": {"https://hooks.example.com/x"}, "on_failure": {"on"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("add a channel: %s", loc)
	}
	id := chat()[0].ID
	less, del := url.Values{"action": {"update"}, "id": {id}, "on_success": {"on"}}, url.Values{"action": {"delete"}, "id": {id}}
	for _, f := range []url.Values{less, del} {
		if _, page := post("/settings/chat", f); !strings.Contains(page, `name="reauth_password"`) || !strings.Contains(page, `name="action" value="`+f.Get("action")+`"`) {
			t.Errorf("%s does not ask", f.Get("action"))
		}
		if loc, _ := post("/settings/chat", f, "confirm", "1"); !strings.Contains(loc, "to confirm") {
			t.Errorf("%s without the password: %s", f.Get("action"), loc)
		}
	}
	if c := chat(); len(c) != 1 || !c[0].OnFailure {
		t.Fatalf("changed without a confirmation: %+v", c)
	}
	if loc, _ := post("/settings/chat", url.Values{"action": {"update"}, "id": {id}, "on_failure": {"on"}, "on_warning": {"on"}}); !strings.Contains(loc, "msg=") {
		t.Errorf("more messages ask: %s", loc)
	}
	if loc, _ := post("/settings/chat", del, "confirm", "1", "reauth_password", "admin-pass-123"); !strings.Contains(loc, "msg=") || len(chat()) != 0 {
		t.Errorf("remove a channel: %s", loc)
	}
}
