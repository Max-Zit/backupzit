package m365

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// A message that moved past the page read next is found by a second list, and
// one that both pages name counts once. A folder that is complete, or stays
// shorter than Microsoft says, is not listed again and again.
func TestMessagesMissedBetweenPages(t *testing.T) {
	var mu sync.Mutex
	lists := map[string]int{}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		out := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		page := func(next string, ids ...string) {
			var v []map[string]string
			for _, id := range ids {
				v = append(v, map[string]string{"id": id, "subject": id, "receivedDateTime": "2026-01-02T03:04:05Z", "lastModifiedDateTime": "2026-01-02T03:04:05Z"})
			}
			a := map[string]any{"value": v}
			if next != "" {
				a["@odata.nextLink"] = srv.URL + r.URL.Path + "?page=" + next
			}
			out(a)
		}
		p := strings.TrimPrefix(r.URL.Path, "/v1.0/users/u1/")
		second := r.URL.Query().Get("page") != ""
		mu.Lock()
		if strings.HasSuffix(p, "/messages") && !second {
			lists[p]++
		}
		n := lists[p]
		mu.Unlock()
		switch {
		case strings.HasSuffix(p, "/token"):
			out(map[string]any{"access_token": "e30.e30.sig", "expires_in": 3600})
		case p == "/v1.0/users":
			out(map[string]any{"value": []map[string]string{{"id": "u1", "userPrincipalName": "ana@t.test"}}})
		case p == "mailFolders":
			out(map[string]any{"value": []map[string]any{
				{"id": "moved", "displayName": "Moved", "totalItemCount": 4},
				{"id": "whole", "displayName": "Whole", "totalItemCount": 1},
				{"id": "short", "displayName": "Short", "totalItemCount": 9},
				{"id": "once", "displayName": "Once", "totalItemCount": 9}}})
		case p == "mailFolders/once/messages" && n == 1:
			page("", "g")
		case p == "mailFolders/moved/messages" && !second:
			page("2", "a", "b")
		case p == "mailFolders/moved/messages" && n == 1:
			page("", "b", "d") // c moved to the first page after that was read
		case p == "mailFolders/moved/messages":
			page("", "c", "d")
		case p == "mailFolders/whole/messages":
			page("", "e")
		case p == "mailFolders/short/messages":
			page("", "f")
		case strings.HasSuffix(p, "/$value"):
			_, _ = fmt.Fprint(w, "mail "+p)
		default:
			w.WriteHeader(404)
			out(map[string]any{"error": map[string]string{"code": "x", "message": p}})
		}
	}))
	defer srv.Close()
	l, g := LoginURL, GraphURL
	defer func() { LoginURL, GraphURL = l, g }()
	LoginURL, GraphURL = srv.URL, srv.URL+"/v1.0"
	res, err := Backup(context.Background(), newRepo(t), NewClient(testCreds), Options{Mail: true})
	if err != nil || len(res.Snapshot.Stats.Errors) > 0 {
		t.Fatalf("%v %+v", err, res)
	}
	if res.Snapshot.Stats.Files != 7 { // the second list of "once" fails
		t.Errorf("%d messages, want 7", res.Snapshot.Stats.Files)
	}
	if lists["mailFolders/moved/messages"] != 2 || lists["mailFolders/whole/messages"] != 1 || lists["mailFolders/short/messages"] != 2 || lists["mailFolders/once/messages"] != 2 {
		t.Errorf("listed %v", lists)
	}
}
