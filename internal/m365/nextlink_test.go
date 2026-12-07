package m365

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// S8: a next page on another host (or with another scheme) is not followed,
// so the access token never goes there; a list that never ends stops at
// maxPages.
func TestNextLinkSameHostOnly(t *testing.T) {
	var stolen atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			stolen.Add(1)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"value": []User{{ID: "x"}}})
	}))
	defer other.Close()
	var next atomic.Value // string, read by the server
	var calls atomic.Int32
	graph := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"value": []User{{ID: "u"}}, "@odata.nextLink": next.Load()})
	}))
	defer graph.Close()
	defer func(old string, oldMax int) { GraphURL, maxPages = old, oldMax }(GraphURL, maxPages)
	GraphURL = graph.URL + "/v1.0"
	c := NewClient(Credentials{Tenant: "t", Client: "c", Secret: "s"})
	c.token, c.expires = "tok", time.Now().Add(time.Hour)

	for _, n := range []string{
		other.URL + "/v1.0/users?$skiptoken=1",
		strings.Replace(graph.URL, "http://", "ftp://", 1) + "/v1.0/users",
		strings.Replace(graph.URL, "http://", "http://user:pw@", 1) + "/v1.0/users",
		"//evil.example/v1.0/users",
		"/relative/users",
	} {
		next.Store(n)
		users, err := c.Users(context.Background())
		if err == nil || !strings.Contains(err.Error(), "another address") {
			t.Errorf("next link %s: %d users, err %v", n, len(users), err)
		}
	}
	if stolen.Load() != 0 {
		t.Errorf("the token was sent to another host %d times", stolen.Load())
	}

	// The same host is followed, up to maxPages pages.
	maxPages = 5
	next.Store(graph.URL + "/v1.0/users?$skiptoken=again")
	calls.Store(0)
	if _, err := c.Users(context.Background()); err == nil || !strings.Contains(err.Error(), "more than 5 pages") {
		t.Errorf("endless list: %v", err)
	}
	if calls.Load() != 5 {
		t.Errorf("%d pages read, want 5", calls.Load())
	}
}
