package server_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/server"
	"github.com/max-zit/backupzit/internal/testutil"
)

// 0.67: the access data of a storage target changes on its "Change credentials"
// page: tested before saving (wrong data never replaces working data), with
// the password confirmed again, empty fields kept, secrets never shown, the
// location unchanged and the audit log naming the fields, not the values.
func TestTargetAccessChange(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	srv, err := testutil.StartSFTPServer("bz", "new-secret")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	// The target still has the old password, which the server no longer takes.
	id, err := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "sftp", URL: srv.URL("/repo"), SFTPPassword: "old-secret", SFTPHostKey: srv.Fingerprint})
	if err != nil {
		t.Fatal(err)
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	page := fmt.Sprintf("/targets/%d/access", id)
	_, _, body := admin.do("GET", page, nil)
	for _, want := range []string{`name="sftp_password"`, `name="reauth_password"`, "Test and save", srv.URL("/repo")} {
		if !strings.Contains(body, want) {
			t.Errorf("access page lacks %q", want)
		}
	}
	if strings.Contains(body, "old-secret") {
		t.Fatal("the page shows the saved password")
	}
	if _, _, list := admin.do("GET", "/targets", nil); !strings.Contains(list, page) {
		t.Error("the storage list has no link to change the credentials")
	}
	post := func(v url.Values) string {
		_, loc, _ := admin.do("POST", page, v)
		return unflash(loc)
	}
	password := func() string {
		x, _ := e.store.GetTarget(ctx, id)
		return x.SFTPPassword
	}
	if loc := post(url.Values{"sftp_password": {"new-secret"}}); !strings.Contains(loc, "password to confirm") || password() != "old-secret" {
		t.Fatalf("saved without the password confirmed: %s", loc)
	}
	if loc := post(url.Values{"sftp_password": {"wrong"}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "Not saved: the storage cannot be reached with the new access data") || password() != "old-secret" {
		t.Fatalf("wrong data saved: %s (password %q)", loc, password())
	}
	if loc := post(url.Values{"reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "Nothing changed") {
		t.Fatalf("empty form: %s", loc)
	}
	if loc := post(url.Values{"sftp_host_key": {"not a fingerprint"}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "SHA256") {
		t.Fatalf("bad fingerprint: %s", loc)
	}
	if loc := post(url.Values{"sftp_password": {"new-secret"}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "Credentials of nas saved") {
		t.Fatalf("change: %s", loc)
	}
	x, _ := e.store.GetTarget(ctx, id)
	if x.SFTPPassword != "new-secret" || x.URL != srv.URL("/repo") || x.SFTPHostKey != srv.Fingerprint {
		t.Fatalf("after change: %+v", x)
	}
	entries, _ := e.store.ListAudit(ctx, 20)
	found := false
	for _, a := range entries {
		if a.Action == "storage.access" {
			found = strings.Contains(a.Detail, "nas: changed password")
			if strings.Contains(a.Detail, "new-secret") {
				t.Fatal("the audit log holds the password")
			}
		}
	}
	if !found {
		t.Error("no audit entry")
	}
	// Viewers cannot open or change it.
	if _, err := e.store.CreateUser(ctx, server.User{Username: "vera", DisplayName: "Vera", Role: "viewer"}, "vera-password-1"); err != nil {
		t.Fatal(err)
	}
	viewer, _, _ := newClientLogin(t, e, "vera", "vera-password-1")
	if code, _, _ := viewer.do("GET", page, nil); code != 403 {
		t.Errorf("viewer got %d", code)
	}
}
