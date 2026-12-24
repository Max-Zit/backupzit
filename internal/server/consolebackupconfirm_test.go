package server_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/server"
)

// L1: turning the console backup off or keeping fewer backups needs the
// password, or a second user with four-eyes approval; other changes do not.
func TestConsoleBackupWeakerNeedsConfirmation(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	tid, err := e.store.CreateTarget(ctx, server.Target{Name: "s3", Kind: "s3", URL: "s3://127.0.0.1:1/b?tls=false", S3AccessKey: "k", S3SecretKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	form := func(on bool, hour, keep int, pw string) url.Values {
		v := url.Values{"target_id": {fmt.Sprint(tid)}, "hour": {fmt.Sprint(hour)}, "keep": {fmt.Sprint(keep)}}
		if on {
			v.Set("enabled", "on")
		}
		if pw != "" {
			v.Set("reauth_password", pw)
		}
		return v
	}
	stored := func() (c server.ConsoleBackupSettings) {
		t.Helper()
		if err := e.store.GetSetting(ctx, "console_backup", &c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	save := func(want string, v url.Values) {
		t.Helper()
		if _, loc, _ := admin.do("POST", "/settings/console", v); !strings.Contains(loc, want) {
			t.Fatalf("%v: %s, want %s", v, loc, want)
		}
	}
	save("msg=", form(true, 3, 7, "")) // the first set-up
	save("msg=", form(true, 4, 9, "")) // another hour, more backups
	if _, _, body := admin.do("GET", "/settings/console", nil); !strings.Contains(body, "needed only when you turn the console backup off or keep fewer backups") {
		t.Error("the form lacks the password field")
	}
	save("err=", form(true, 4, 1, ""))
	save("err=", form(false, 4, 9, ""))
	save("err=", form(false, 4, 9, "wrong"))
	if c := stored(); !c.Enabled || c.Keep != 9 {
		t.Fatalf("changed without confirmation: %+v", c)
	}
	save("msg=", form(true, 4, 5, "admin-pass-123"))
	if c := stored(); c.Keep != 5 {
		t.Fatalf("not saved with the password: %+v", c)
	}

	admin, admin2 := fourEyesPair(t, e)
	approve := func() string {
		t.Helper()
		_, loc, _ := admin2.do("POST", fmt.Sprintf("/approvals/%d/approve", newestPending(t, e, "settings.console")), url.Values{})
		return loc
	}
	save("msg=Waiting", form(false, 4, 5, "admin-pass-123"))
	if c := stored(); !c.Enabled {
		t.Fatal("turned off before the approval")
	}
	save("msg=Console", form(true, 6, 5, "")) // harmless: saved at once
	if loc := approve(); !strings.Contains(loc, "err=") {
		t.Errorf("a request from before the last change was carried out: %s", loc)
	}
	save("msg=Waiting", form(false, 6, 5, ""))
	if loc := approve(); !strings.Contains(loc, "msg=") {
		t.Fatalf("approve: %s", loc)
	}
	if c := stored(); c.Enabled || c.Keep != 5 || c.Hour != 6 {
		t.Errorf("after the approval: %+v", c)
	}
}
