package agent

import (
	"context"
	"io"
	"log/slog"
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

// #86: retention on immutable storage (Object Lock, hardened repository)
// says the space is marked for deletion, not freed: deleting there only
// adds delete markers until the locks end.
func TestRetentionSaysWhenTheSpaceIsFreed(t *testing.T) {
	for _, tc := range []struct {
		name     string
		url      string
		lockDays int
		want     string
	}{
		{"plain", "", 0, ", freed "},
		{"object lock", "s3://s3.example.com/bucket/pc1", 30, "for deletion; the storage frees it when the locks end"},
		{"hardened", "hardened://nas:8500/pc1", 0, "for deletion; the storage frees it when the locks end"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			be, err := backend.OpenLocal(filepath.Join(dir, "repo"))
			if err != nil {
				t.Fatal(err)
			}
			r, err := repo.Init(ctx, be, repo.Password("retention-freed"))
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			src := filepath.Join(dir, "src")
			if err := os.MkdirAll(src, 0o755); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 2; i++ {
				if err := os.WriteFile(filepath.Join(src, "f.txt"), []byte(strings.Repeat("x", 1000*(i+1))), 0o644); err != nil {
					t.Fatal(err)
				}
				if _, err := archiver.Run(ctx, r, archiver.Options{Paths: []string{src}, Version: "test", Tags: []string{jobTag(5)}}); err != nil {
					t.Fatal(err)
				}
				time.Sleep(10 * time.Millisecond)
			}
			url := tc.url
			if url == "" {
				url = filepath.Join(dir, "repo")
			}
			a := &Agent{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
			run := api.Run{ID: 1, JobID: 5, Retention: &repo.RetentionPolicy{KeepLast: 1}, Repository: api.Repository{URL: url, S3LockDays: tc.lockDays}}
			forgotten, note, warn := a.applyRetention(ctx, r, run)
			if len(forgotten) != 1 || warn || !strings.HasPrefix(note, "removed 1 old backup") || !strings.Contains(note, tc.want) {
				t.Fatalf("forgotten %v, note %q, warn %v", forgotten, note, warn)
			}
			if tc.lockDays > 0 || tc.url != "" {
				if strings.Contains(note, "freed ") {
					t.Errorf("immutable storage, but the note says freed: %q", note)
				}
			}
		})
	}
}
