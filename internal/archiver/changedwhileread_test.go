package archiver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
)

// G4: a file whose size changed while it was read is stored as read,
// counted and reported, and is no error of the backup.
func TestChangedWhileRead(t *testing.T) {
	ctx := context.Background()
	r := testRepo(t)
	src := t.TempDir()
	grow := filepath.Join(src, "app.log")
	if err := os.WriteFile(grow, []byte("line 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "still.txt"), []byte("same"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := openSource
	t.Cleanup(func() { openSource = old })
	openSource = func(p string) (io.ReadCloser, error) {
		if filepath.Base(p) == "app.log" {
			return io.NopCloser(bytes.NewReader([]byte("line 1\nline 2\n"))), nil // grew
		}
		return old(p)
	}
	var reported []string
	sn, err := Run(ctx, r, Options{Paths: []string{src}, NoParent: true, FileReaders: 1,
		ChangedWhileRead: func(p string) { reported = append(reported, p) }})
	if err != nil {
		t.Fatal(err)
	}
	if sn.Stats.FilesChangedWhileRead != 1 || !slices.Equal(reported, []string{grow}) {
		t.Fatalf("changed %d, reported %v", sn.Stats.FilesChangedWhileRead, reported)
	}
	if len(sn.Stats.Errors) != 0 {
		t.Errorf("errors: %v", sn.Stats.Errors)
	}
	// Stats of backups without such files keep the JSON they had.
	b, _ := json.Marshal(repo.SnapshotStats{Files: 1})
	if strings.Contains(string(b), "changed_while_read") {
		t.Errorf("empty count in the JSON: %s", b)
	}
}
