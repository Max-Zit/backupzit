package server

import (
	"net/http/httptest"
	"testing"
)

// Body limits per path: a SAML response with many groups still fits, the
// sign-in form stays small, agents limit their own bodies.
func TestBodyLimit(t *testing.T) {
	for _, c := range []struct {
		method, path string
		want         int64
	}{
		{"POST", "/login/sso/acs", 1 << 20},
		{"POST", "/login", 64 << 10},
		{"POST", "/login/2fa", 64 << 10},
		{"POST", "/jobs", 8 << 20},
		{"POST", "/settings/updates/upload", 4 << 30},
		{"POST", "/api/agent/poll", 0},
		{"GET", "/login/sso/acs", 0},
	} {
		if got := bodyLimit(httptest.NewRequest(c.method, c.path, nil)); got != c.want {
			t.Errorf("%s %s: %d, want %d", c.method, c.path, got, c.want)
		}
	}
	if maxSAMLBody < 512<<10 || maxSAMLBody > 1<<20 {
		t.Errorf("SAML limit %d outside 512 KiB to 1 MiB", maxSAMLBody)
	}
}
