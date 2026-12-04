package repo

import (
	"context"
	"errors"
	"testing"

	"github.com/max-zit/backupzit/internal/backend"
)

// E2: a blob larger than the repository can read back fails the save, with
// one writer and with parallel writers, instead of making a backup that
// cannot be restored.
func TestSaveRefusesBlobsTooLargeToRead(t *testing.T) {
	old := maxBlobSave
	maxBlobSave = 1 << 20
	t.Cleanup(func() { maxBlobSave = old })
	ctx := context.Background()
	be, _ := backend.OpenLocal(t.TempDir())
	r, err := Init(ctx, be, Password("x"))
	if err != nil {
		t.Fatal(err)
	}
	big := make([]byte, 1<<20+1)
	if _, _, err := r.SaveBlob(ctx, TreeBlob, big); !errors.Is(err, ErrBlobTooLarge) {
		t.Errorf("SaveBlob: %v", err)
	}
	w, err := NewBlobWriter(ctx, r, 4)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.Save(ctx, DataBlob, big); !errors.Is(err, ErrBlobTooLarge) {
		t.Errorf("BlobWriter.Save: %v", err)
	}
	if _, _, err := r.SaveBlob(ctx, DataBlob, big[:1<<20]); err != nil {
		t.Errorf("a blob at the limit: %v", err)
	}
}
