package agent

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/archiver"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// Retention asks the console right before it removes anything: a VM that was
// started from a backup while the run was going on keeps that backup, and
// without an answer nothing goes (0.84, S1).
func TestRetentionAsksWhatMustStay(t *testing.T) {
	old := keepRetry
	keepRetry = time.Millisecond
	defer func() { keepRetry = old }()
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		answer  func(w http.ResponseWriter, ids []string)
		removed int
		warn    bool
	}{
		{"nothing new", func(w http.ResponseWriter, _ []string) { _ = json.NewEncoder(w).Encode(api.KeepReply{}) }, 2, false},
		{"a VM runs from the oldest", func(w http.ResponseWriter, ids []string) {
			_ = json.NewEncoder(w).Encode(api.KeepReply{KeepSnapshots: ids[:1]})
		}, 1, false},
		{"paused meanwhile", func(w http.ResponseWriter, _ []string) { _ = json.NewEncoder(w).Encode(api.KeepReply{Hold: true}) }, 0, true},
		{"database error", func(w http.ResponseWriter, _ []string) {
			w.WriteHeader(500)
			_ = json.NewEncoder(w).Encode(api.Error{Error: "database error"})
		}, 0, true},
		{"older console", func(w http.ResponseWriter, _ []string) { http.Error(w, "404 page not found", 404) }, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			be, err := backend.OpenLocal(filepath.Join(dir, "repo"))
			if err != nil {
				t.Fatal(err)
			}
			r, err := repo.Init(ctx, be, repo.Password("keep-now"))
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			src := filepath.Join(dir, "src")
			if err := os.MkdirAll(src, 0o755); err != nil {
				t.Fatal(err)
			}
			var ids []string
			for i := range 3 {
				if err := os.WriteFile(filepath.Join(src, "f.txt"), []byte(strings.Repeat("x", 1000*(i+1))), 0o600); err != nil {
					t.Fatal(err)
				}
				sn, err := archiver.Run(ctx, r, archiver.Options{Paths: []string{src}, Version: "test", Tags: []string{jobTag(5)}})
				if err != nil {
					t.Fatal(err)
				}
				ids = append(ids, sn.ID.String())
				time.Sleep(10 * time.Millisecond)
			}
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path != "/api/agent/runs/7/keep" || req.Method != http.MethodPost {
					t.Errorf("asked %s %s", req.Method, req.URL.Path)
				}
				tc.answer(w, ids)
			}))
			defer ts.Close()
			a := &Agent{log: slog.New(slog.NewTextHandler(io.Discard, nil)), client: &Client{cfg: &Config{ServerURL: ts.URL}, http: ts.Client()}}
			run := api.Run{ID: 7, JobID: 5, Retention: &repo.RetentionPolicy{KeepLast: 1}, Repository: api.Repository{URL: filepath.Join(dir, "repo")}}
			forgotten, note, warn := a.applyRetention(ctx, r, run)
			if len(forgotten) != tc.removed || warn != tc.warn {
				t.Errorf("removed %d, warn %v: %s", len(forgotten), warn, note)
			}
			for _, id := range forgotten {
				if tc.removed == 1 && id == ids[0] {
					t.Error("removed the backup a VM runs from")
				}
			}
		})
	}
}
