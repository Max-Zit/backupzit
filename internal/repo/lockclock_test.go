package repo

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
)

// A lock is stale when its holder stopped refreshing it. The time written in
// the lock is the holder's clock: one 45 minutes behind makes a fresh lock
// look dead and lets a prune run over a backup. Storage that tells when it
// last saw the lock (a share, a disk, an SFTP server) settles it; a lock is
// only ignored when both times are old.
func TestLockStaleNeedsStorageTimeToo(t *testing.T) {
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

	plant := func(name string, written time.Time, touched time.Time) {
		t.Helper()
		b, _ := json.Marshal(lockFile{Time: written, Exclusive: false, Hostname: "behind", PID: 7})
		if err := be.Save(ctx, "locks/"+name, b); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(filepath.Join(dir, "locks", name), touched, touched); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()

	// Written by a clock 45 minutes behind, but saved just now: alive.
	plant("skewed", now.Add(-45*time.Minute), now)
	if _, err := r.Lock(ctx, true, 0); !errors.Is(err, ErrLocked) {
		t.Fatalf("a fresh lock with a clock 45 minutes behind was ignored: %v", err)
	}
	// A lock nobody refreshed for an hour, by either time: dead.
	if err := be.Remove(ctx, "locks/skewed"); err != nil {
		t.Fatal(err)
	}
	plant("dead", now.Add(-time.Hour), now.Add(-time.Hour))
	l, err := r.Lock(ctx, true, 0)
	if err != nil {
		t.Fatalf("a lock old by both times still blocks: %v", err)
	}
	_ = l.Unlock()
}
