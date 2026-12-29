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
	"time"
)

// A mailbox of many folders is listed with at most four requests at once, is
// complete, and while Microsoft asks to wait no other request goes there.
func TestMailboxListedInParallel(t *testing.T) {
	const folders = 60
	var mu sync.Mutex
	now, most, asked := 0, 0, map[string]int{}
	var pause time.Time
	early := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		out := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		if strings.HasSuffix(r.URL.Path, "/token") {
			out(map[string]any{"access_token": "e30.e30.sig", "expires_in": 3600})
			return
		}
		mu.Lock()
		now++
		most = max(most, now)
		asked[r.URL.Path]++
		n, first := len(asked), asked[r.URL.Path] == 1
		if time.Now().Before(pause) {
			early++
		}
		mu.Unlock()
		defer func() { mu.Lock(); now--; mu.Unlock() }()
		time.Sleep(5 * time.Millisecond)
		p := strings.TrimPrefix(r.URL.Path, "/v1.0/users/u1/")
		if n == 30 && first {
			defer time.AfterFunc(100*time.Millisecond, func() { // when the answer has arrived
				mu.Lock()
				pause = time.Now().Add(700 * time.Millisecond)
				mu.Unlock()
			})
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(429)
			return
		}
		switch {
		case r.URL.Path == "/v1.0/users":
			out(map[string]any{"value": []map[string]string{{"id": "u1", "userPrincipalName": "ana@t.test"}}})
		case p == "mailFolders":
			var v []map[string]any
			for i := range folders {
				v = append(v, map[string]any{"id": fmt.Sprint("f", i), "displayName": fmt.Sprint("Folder ", i), "childFolderCount": i % 2, "totalItemCount": 1})
			}
			out(map[string]any{"value": v})
		case strings.HasSuffix(p, "/childFolders"):
			id := strings.Split(p, "/")[1]
			out(map[string]any{"value": []map[string]any{{"id": id + "c", "displayName": "Below", "totalItemCount": 1}}})
		case strings.HasSuffix(p, "/messages"):
			id := strings.Split(p, "/")[1]
			out(map[string]any{"value": []map[string]any{{"id": "m-" + id, "subject": "about " + id, "receivedDateTime": "2026-01-02T03:04:05Z", "lastModifiedDateTime": "2026-01-02T03:04:05Z"}}})
		case strings.HasSuffix(p, "/$value"):
			_, _ = w.Write([]byte("mail " + p))
		default:
			w.WriteHeader(404)
			out(map[string]any{"error": map[string]string{"code": "x", "message": p}})
		}
	}))
	defer srv.Close()
	l, g, old := LoginURL, GraphURL, retryWait
	defer func() { LoginURL, GraphURL, retryWait = l, g, old }()
	LoginURL, GraphURL = srv.URL, srv.URL+"/v1.0"
	retryWait = func(int, string) time.Duration { return time.Second }
	r := newRepo(t)
	res, err := Backup(context.Background(), r, NewClient(testCreds), Options{Mail: true})
	if err != nil || len(res.Snapshot.Stats.Errors) > 0 {
		t.Fatalf("%v %+v", err, res)
	}
	if res.Snapshot.Stats.Files != folders+folders/2 {
		t.Errorf("%d messages, want %d", res.Snapshot.Stats.Files, folders+folders/2)
	}
	if most > 4 || most < 3 {
		t.Errorf("%d requests at once", most)
	}
	if early > 0 {
		t.Errorf("%d requests while Microsoft asked to wait", early)
	}
	for p, n := range asked {
		if n > 2 || n == 2 && !strings.Contains(p, "f") {
			t.Errorf("%s asked %d times", p, n)
		}
	}
	if s := serviceOf(GraphURL + "/users/u1/drive?x"); s != "files" || serviceOf(GraphURL+"/users/u1/messages/1/$value") != "mailbox u1" || serviceOf(GraphURL+"/drives/d/root/delta") != "files" {
		t.Errorf("services: %s", s)
	}
}
