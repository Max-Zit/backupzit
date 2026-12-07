package repo_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// A config or key files that were read but cannot be used are
// ErrUnreadable (trying again does not help), with the cause's message; a
// storage error and a wrong key are not.
func TestOpenUnreadable(t *testing.T) {
	ctx := context.Background()
	be, err := backend.Open(ctx, filepath.Join(t.TempDir(), "repo"), backend.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()
	r, err := repo.Init(ctx, be, repo.Password("key"))
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	if _, err := repo.Open(ctx, be, repo.Password("other")); !errors.Is(err, repo.ErrWrongPassword) || errors.Is(err, repo.ErrUnreadable) {
		t.Errorf("another key: %v", err)
	}
	keys, _ := be.List(ctx, "keys")
	for _, k := range keys {
		_ = be.Remove(ctx, k)
	}
	if _, err := repo.Open(ctx, be, repo.Password("key")); !errors.Is(err, repo.ErrUnreadable) || !strings.Contains(err.Error(), "no key files") {
		t.Errorf("no key files: %v", err)
	}
	for cfg, want := range map[string]string{"{not json": "parse config", `{"version": 99}`: "unsupported repository version 99"} {
		_ = be.Remove(ctx, "config")
		if err := be.Save(ctx, "config", []byte(cfg)); err != nil {
			t.Fatal(err)
		}
		if _, err := repo.Open(ctx, be, repo.Password("key")); !errors.Is(err, repo.ErrUnreadable) || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("config %q: %v", cfg, err)
		}
	}
}
