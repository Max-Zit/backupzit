package server

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// closedFails is a backend that refuses every call after Close, the way a
// closed SMB connection hangs (#156).
type closedFails struct {
	backend.Backend
	closed atomic.Bool
}

var errUsedAfterClose = errors.New("backend used after Close")

func (c *closedFails) Close() error { c.closed.Store(true); return nil }
func (c *closedFails) List(ctx context.Context, dir string) ([]string, error) {
	if c.closed.Load() {
		return nil, errUsedAfterClose
	}
	return c.Backend.List(ctx, dir)
}
func (c *closedFails) Remove(ctx context.Context, name string) error {
	if c.closed.Load() {
		return errUsedAfterClose
	}
	return c.Backend.Remove(ctx, name)
}
func (c *closedFails) Load(ctx context.Context, name string) ([]byte, error) {
	if c.closed.Load() {
		return nil, errUsedAfterClose
	}
	return c.Backend.Load(ctx, name)
}

// A console backup folder that is not the console's own is deleted and
// started anew: the delete runs on the storage after the repository was
// opened and closed, so closing the repository must leave the storage open.
func TestConsoleRepoStartOverAfterOpen(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "backupzit-console")
	raw, err := backend.Open(ctx, dir, backend.Options{})
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, raw, repo.Password("console-key"))
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	raw, _ = backend.Open(ctx, dir, backend.Options{})
	be := &closedFails{Backend: raw}
	if err := prepareConsoleRepoOn(ctx, be, "", "console-key", func(string) (bool, error) { return false, nil }); err != nil {
		t.Fatalf("starting over: %v", err)
	}
	if be.closed.Load() {
		t.Fatal("the storage was closed with the repository")
	}
	if names, _ := raw.List(ctx, "keys"); len(names) != 0 {
		t.Fatalf("old repository not deleted: keys %v", names)
	}
}

// 0.75 review S5: when the database cannot say which repository is the
// console's own, the console backup stops; the console backups on the
// storage stay.
func TestConsoleRepoKeptOnDatabaseError(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "backupzit-console")
	be, err := backend.Open(ctx, dir, backend.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()
	r, err := repo.Init(ctx, keepOpen{be}, repo.Password("console-key"))
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	dbErr := errors.New("connection refused")
	err = prepareConsoleRepoOn(ctx, be, "", "console-key", func(string) (bool, error) { return false, dbErr })
	if !errors.Is(err, dbErr) {
		t.Fatalf("got %v, want the database error", err)
	}
	if names, _ := be.List(ctx, "keys"); len(names) == 0 {
		t.Fatal("the console backups were deleted on a database error")
	}
}
