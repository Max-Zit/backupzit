package server

import (
	"net/http/httptest"
	"testing"
)

// #153: the page to come back to after signing in is a path on this
// console, never another site, and never a sign-in page (no loop).
func TestSafeNext(t *testing.T) {
	long := "/runs?q="
	for len(long) <= maxNext {
		long += "aaaaaaaaaa"
	}
	for _, c := range []struct{ in, want string }{
		{"/runs/5", "/runs/5"},
		{"/runs?status=failed&page=2", "/runs?status=failed&page=2"},
		{"/docs/security#sessions", "/docs/security#sessions"},
		{"/", ""},
		{"", ""},
		{"runs", ""},
		{"//evil.example/x", ""},
		{"///evil.example", ""},
		{`/\evil.example`, ""},
		{`/runs\..\x`, ""},
		{"https://evil.example/", ""},
		{"javascript:alert(1)", ""},
		{"/\t/evil.example", ""},
		{"/runs\n", ""},
		{"/login", ""},
		{"/login?next=/runs", ""},
		{"/login/2fa", ""},
		{"/login/sso", ""},
		{"/logout", ""},
		{"/session/left", ""},
		{"/loginx", "/loginx"},
		{long, ""},
	} {
		if got := safeNext(c.in); got != c.want {
			t.Errorf("safeNext(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestReturnPathAndLoginURL(t *testing.T) {
	for _, c := range []struct{ method, target, referer, want string }{
		{"GET", "/jobs", "", "/login?next=%2Fjobs"},
		{"GET", "/runs?status=failed", "", "/login?next=%2Fruns%3Fstatus%3Dfailed"},
		{"GET", "/", "", "/login"},
		// A signed message does not come back after the sign-in.
		{"GET", "/jobs?msg=Saved&sig=abc", "", "/login?next=%2Fjobs"},
		{"GET", "/runs/5/files?path=C&msg=x&sig=y", "", "/login?next=%2Fruns%2F5%2Ffiles%3Fpath%3DC"},
		// A form sent: back to the page it was on.
		{"POST", "/runs/5/files-download", "https://console.example/runs/5/files?path=C", "/login?next=%2Fruns%2F5%2Ffiles%3Fpath%3DC"},
		{"POST", "/jobs/3", "", "/login"},
		{"POST", "/jobs/3", "https://console.example/login", "/login"},
	} {
		r := httptest.NewRequest(c.method, "https://console.example"+c.target, nil)
		if c.referer != "" {
			r.Header.Set("Referer", c.referer)
		}
		if got := loginURL(r); got != c.want {
			t.Errorf("%s %s: loginURL = %q, want %q", c.method, c.target, got, c.want)
		}
	}
}
