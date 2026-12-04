package repo

import (
	"context"
	"errors"
	"testing"

	"github.com/max-zit/backupzit/internal/backend"
)

// ReplaceKey: afterwards the new key opens the repository with all its
// data, the old one no longer does.
func TestReplaceKey(t *testing.T) {
	ctx := context.Background()
	be, _ := backend.OpenLocal(t.TempDir())
	r, err := Init(ctx, be, Password("recovery-key"))
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := r.SaveBlob(ctx, DataBlob, []byte("console secrets"))
	if err != nil || r.Flush(ctx) != nil {
		t.Fatal(err)
	}
	if err := ReplaceKey(ctx, be, "recovery-key", "console-key"); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, be, Password("recovery-key")); !errors.Is(err, ErrWrongPassword) {
		t.Errorf("the old key still opens: %v", err)
	}
	r2, err := Open(ctx, be, Password("console-key"))
	if err != nil {
		t.Fatal(err)
	}
	if b, err := r2.LoadBlob(ctx, DataBlob, id); err != nil || string(b) != "console secrets" {
		t.Errorf("data after the new key: %q %v", b, err)
	}
	if err := ReplaceKey(ctx, be, "wrong", "other"); !errors.Is(err, ErrWrongPassword) {
		t.Errorf("a wrong old key: %v", err)
	}
}
