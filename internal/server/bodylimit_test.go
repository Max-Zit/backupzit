package server_test

import (
	"net/http"
	"strings"
	"testing"
)

// Before a sign-in the console reads at most a small form; a huge body is
// refused up front instead of being buffered.
func TestRequestBodiesAreLimited(t *testing.T) {
	e := setup(t)
	c := newClient(t, e)
	req, err := http.NewRequest("POST", e.ts.URL+"/login", strings.NewReader("username=admin&password="+strings.Repeat("a", 200<<10)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", e.ts.URL)
	resp, err := c.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized login form: status %d", resp.StatusCode)
	}
}
