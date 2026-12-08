package server_test

import (
	"net/url"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/server"
)

// The HSTS switch is on by default, the access form turns it off and on,
// and a form without the switch (scripts) leaves it as it is.
func TestHSTSSwitch(t *testing.T) {
	e := setup(t)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	if _, _, body := admin.do("GET", "/settings/security", nil); !strings.Contains(body, `name="hsts" checked`) {
		t.Error("HSTS not on by default")
	}
	stored := func() server.WebAccess {
		t.Helper()
		var a server.WebAccess
		if err := e.store.GetSetting(e.ctx, "web_access", &a); err != nil {
			t.Fatal(err)
		}
		return a
	}
	save := func(form url.Values) {
		t.Helper()
		form.Set("reauth_password", "admin-pass-123")
		if _, loc, _ := admin.do("POST", "/settings/web-access", form); !strings.Contains(loc, "msg=") {
			t.Fatalf("save: %s", loc)
		}
	}
	save(url.Values{"hsts_shown": {"1"}})
	if !stored().NoHSTS {
		t.Error("unticked switch did not turn HSTS off")
	}
	if _, _, body := admin.do("GET", "/settings/security", nil); strings.Contains(body, `name="hsts" checked`) {
		t.Error("page shows HSTS on after turning it off")
	}
	save(url.Values{"allow": {""}})
	if !stored().NoHSTS {
		t.Error("a form without the switch turned HSTS on again")
	}
	save(url.Values{"hsts_shown": {"1"}, "hsts": {"on"}})
	if stored().NoHSTS {
		t.Error("ticked switch did not turn HSTS on")
	}
}
