package server

import (
	"context"
	"errors"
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
	detail, gone := deleteAllBackups(ctx, be, key, 0, noLocks)
	if gone || !strings.Contains(detail, "not deleted") || !strings.Contains(detail, "lock") {
		t.Fatalf("deleted while locked: %q %v", detail, gone)
	}
	if names, _ := be.List(ctx, ""); len(names) < 3 {
		t.Fatalf("files removed while locked: %v", names)
	}
	_ = busy.Unlock()

	detail, gone = deleteAllBackups(ctx, be, key, 0, noLocks)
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
	if detail, gone := deleteAllBackups(ctx, be2, key, 0, noLocks); !gone {
		t.Errorf("repository with another key: %q", detail)
	}
}

// failingLoads is a backend whose reads of names with the prefix fail
// with err (a storage error), and that counts Close.
type failingLoads struct {
	backend.Backend
	prefix string
	err    error
	closed int
}

func (f *failingLoads) Load(ctx context.Context, name string) ([]byte, error) {
	if f.prefix != "" && strings.HasPrefix(name, f.prefix) {
		return nil, f.err
	}
	return f.Backend.Load(ctx, name)
}

func (f *failingLoads) Close() error { f.closed++; return nil }

// S17: only a repository that cannot be opened because of itself (no or a
// damaged config, damaged key files, another key) is deleted without the
// lock; a storage error, a timeout or a cancelled request refuses the
// deletion, since another client may be working in it. The backend stays
// open for the caller.
func TestDeleteAllBackupsUnlockedOnlyWhenUnusable(t *testing.T) {
	ctx := context.Background()
	const key = "recovery-key-for-the-test"
	newRepo := func(t *testing.T) backend.Backend {
		t.Helper()
		be, err := backend.Open(ctx, filepath.Join(t.TempDir(), "repo"), backend.Options{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = be.Close() })
		r, err := repo.Init(ctx, be, repo.Password(key))
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := r.SaveBlob(ctx, repo.DataBlob, []byte("backup data")); err != nil || r.Flush(ctx) != nil {
			t.Fatal(err)
		}
		return be
	}
	left := func(be backend.Backend) int {
		names, _ := be.List(ctx, "")
		return len(names)
	}
	for _, c := range []struct {
		name   string
		prefix string
		err    error
	}{
		{"storage error on config", "config", errors.New("connection reset by peer")},
		{"timeout on config", "config", context.DeadlineExceeded},
		{"storage error on key files", "keys/", errors.New("503 SlowDown")},
		{"storage error on the index", "index/", errors.New("i/o timeout")},
	} {
		t.Run(c.name, func(t *testing.T) {
			be := newRepo(t)
			f := &failingLoads{Backend: be, prefix: c.prefix, err: c.err}
			detail, gone := deleteAllBackups(ctx, f, key, 0, noLocks)
			if gone || !strings.HasPrefix(detail, "not deleted: ") || left(be) < 3 {
				t.Fatalf("deleted after %v: %q, %d files left", c.err, detail, left(be))
			}
			if f.closed != 0 {
				t.Error("the backend was closed")
			}
		})
	}
	t.Run("cancelled", func(t *testing.T) {
		be := newRepo(t)
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if detail, gone := deleteAllBackups(cctx, &failingLoads{Backend: be, prefix: "config", err: context.Canceled}, key, 0, noLocks); gone || left(be) < 3 {
			t.Fatalf("deleted with a cancelled request: %q", detail)
		}
	})
	for _, c := range []struct {
		name  string
		setup func(t *testing.T, be backend.Backend)
	}{
		{"damaged config", func(t *testing.T, be backend.Backend) {
			if err := be.Remove(ctx, "config"); err != nil || be.Save(ctx, "config", []byte("{not json")) != nil {
				t.Fatal(err)
			}
		}},
		{"no config", func(t *testing.T, be backend.Backend) {
			if err := be.Remove(ctx, "config"); err != nil {
				t.Fatal(err)
			}
		}},
		{"no key files", func(t *testing.T, be backend.Backend) {
			keys, _ := be.List(ctx, "keys")
			for _, k := range keys {
				if err := be.Remove(ctx, k); err != nil {
					t.Fatal(err)
				}
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			be := newRepo(t)
			c.setup(t, be)
			f := &failingLoads{Backend: be}
			if detail, gone := deleteAllBackups(ctx, f, key, 0, noLocks); !gone || left(be) != 0 {
				t.Fatalf("not deleted: %q, %d files left", detail, left(be))
			}
			if f.closed != 0 {
				t.Error("the backend was closed")
			}
		})
	}
}
func noLocks() error { return nil }
