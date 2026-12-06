package repo

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
)

// An upload that was cut off (the agent killed, the share gone) leaves its
// temporary file behind. List never shows those, so nothing ever deleted
// them and they took space for good. Prune, which holds the exclusive lock,
// removes the ones older than a day; a fresh one may belong to a client that
// holds no lock and stays.
func TestPruneRemovesOldTempFiles(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "repo")
	be, err := backend.OpenLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := Init(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := os.MkdirAll(filepath.Join(dir, "data", "aa"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(dir, "data", "aa", "deadbeef.tmp-0123456789abcdef")
	fresh := filepath.Join(dir, "data", "aa", "cafebabe.tmp-fedcba9876543210")
	keep := filepath.Join(dir, "data", "aa", "notatemp")
	for _, p := range []string{old, fresh, keep} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	long := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(old, long, long); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(keep, long, long); err != nil {
		t.Fatal(err)
	}
	l, err := r.Lock(ctx, true, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Unlock()
	st, err := r.Prune(ctx, PruneOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("the old temporary file is still there (%v)", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Errorf("a fresh temporary file was removed: %v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("a file that is no temporary file was removed: %v", err)
	}
	if st.TempRemoved != 1 {
		t.Errorf("TempRemoved %d, want 1", st.TempRemoved)
	}
	// A dry run touches nothing.
	if err := os.WriteFile(old, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(old, long, long)
	if _, err := r.Prune(ctx, PruneOptions{DryRun: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); err != nil {
		t.Errorf("a dry run removed a temporary file: %v", err)
	}
}
