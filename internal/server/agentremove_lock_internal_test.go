package server

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// S17: "delete all backups" of a removed agent takes the repository's
// exclusive lock: not while another client works in it; afterwards
// everything goes, the lock files too.
func TestDeleteAllBackupsTakesExclusiveLock(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "repo")
	be, err := backend.Open(ctx, dir, backend.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()
	const key = "recovery-key-for-the-test"
	r, err := repo.Init(ctx, be, repo.Password(key))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.SaveBlob(ctx, repo.DataBlob, []byte("backup data")); err != nil || r.Flush(ctx) != nil {
		t.Fatal(err)
	}
	// Another client (a running backup) holds a shared lock.
	busy, err := r.Lock(ctx, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	detail, gone := deleteAllBackups(ctx, be, key, 0)
	if gone || !strings.Contains(detail, "not deleted") || !strings.Contains(detail, "lock") {
		t.Fatalf("deleted while locked: %q %v", detail, gone)
	}
	if names, _ := be.List(ctx, ""); len(names) < 3 {
		t.Fatalf("files removed while locked: %v", names)
	}
	_ = busy.Unlock()

	detail, gone = deleteAllBackups(ctx, be, key, 0)
	if !gone || !strings.Contains(detail, "repository deleted") {
		t.Fatalf("not deleted: %q", detail)
	}
	if names, _ := be.List(ctx, ""); len(names) != 0 {
		t.Errorf("left on the storage: %v", names)
	}

	// A repository the console cannot open is deleted as before.
	be2, _ := backend.Open(ctx, filepath.Join(t.TempDir(), "other"), backend.Options{})
	defer be2.Close()
	if _, err := repo.Init(ctx, be2, repo.Password("another key")); err != nil {
		t.Fatal(err)
	}
	if detail, gone := deleteAllBackups(ctx, be2, key, 0); !gone {
		t.Errorf("repository with another key: %q", detail)
	}
}
