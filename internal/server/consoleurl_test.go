package server_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/server"
)

// Without --public-url, links in notifications use the address users open
// the console with.
func TestConsoleURLFromBrowser(t *testing.T) {
	e := setup(t)
	e.srv.PublicURL = ""
	if u := e.srv.ConsoleURL(); u != "" {
		t.Fatalf("console URL before any visit: %q", u)
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	admin.do("GET", "/", nil)
	if u := e.srv.ConsoleURL(); u != e.ts.URL {
		t.Errorf("console URL %q, want %q", u, e.ts.URL)
	}

	// A5: a user without the settings permission cannot move it with a
	// forged Host header.
	if _, loc, _ := admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {"view1"}, "role": {"viewer"},
		"password": {"correct-horse-9"}, "password2": {"correct-horse-9"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("create viewer: %s", loc)
	}
	viewer := newClient(t, e)
	if !viewer.login("view1", "correct-horse-9") {
		t.Fatal("viewer login")
	}
	req, _ := http.NewRequest("GET", e.ts.URL+"/", nil)
	req.Host = "evil.example"
	for _, ck := range viewer.c.Jar.Cookies(req.URL) {
		req.AddCookie(ck)
	}
	resp, err := viewer.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("viewer page with another Host: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	if u := e.srv.ConsoleURL(); u != e.ts.URL {
		t.Errorf("viewer moved the console URL to %q", u)
	}

	// 0.86: an administrator's request with another Host does not move it
	// either, except to an address that is the server's own.
	defer server.UseLocalAddrs("192.0.2.10", "192.0.2.11")()
	visit := func(host string) string {
		req, _ := http.NewRequest("GET", e.ts.URL+"/", nil)
		req.Host = host
		for _, ck := range admin.c.Jar.Cookies(req.URL) {
			req.AddCookie(ck)
		}
		// Not through the client's jar: it looks up the cookies of req.Host.
		resp, err := admin.c.Transport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("page as %s: %d", host, resp.StatusCode)
		}
		return strings.TrimPrefix(e.srv.ConsoleURL(), "https://")
	}
	if u := visit("backup.internal:8443"); u != "backup.internal:8443" {
		t.Errorf("the first address other machines can use: %s", u)
	}
	for _, c := range []struct{ host, want string }{
		{"evil.example", "backup.internal:8443"},
		{"192.0.2.99:8443", "backup.internal:8443"},
		{"127.0.0.1:8443", "backup.internal:8443"},
		{"192.0.2.10:8443", "192.0.2.10:8443"},
		{"evil.example", "192.0.2.10:8443"},
		{"192.0.2.11:8443", "192.0.2.11:8443"},
	} {
		if u := visit(c.host); u != c.want {
			t.Errorf("after a visit as %s the console address is %s, want %s", c.host, u, c.want)
		}
	}

	// A sign-in with the password moves it: the console has a new name.
	form := url.Values{"username": {"admin"}, "password": {"admin-pass-123"}}
	req, _ = http.NewRequest("POST", e.ts.URL+"/login", strings.NewReader(form.Encode()))
	req.Host = "new-name.internal"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://new-name.internal")
	resp, err = admin.c.Transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if u := e.srv.ConsoleURL(); u != "https://new-name.internal" {
		t.Errorf("after a sign-in at a new name (%d) the console address is %s", resp.StatusCode, u)
	}

	e.srv.PublicURL = "https://backup.example"
	if u := e.srv.ConsoleURL(); u != "https://backup.example" {
		t.Errorf("public URL not preferred: %q", u)
	}
}
