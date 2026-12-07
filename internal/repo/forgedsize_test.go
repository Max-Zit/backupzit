package repo

import (
	"context"
	"strings"
	"testing"
)

// 0.71 S9: a forged index entry with a stored length no blob can have is
// refused before the read (no gigabyte buffer for it).
func TestLoadBlobRefusesImpossibleLength(t *testing.T) {
	ctx := context.Background()
	be := newMemBackend()
	r := newTestRepo(t, be, 64<<10)
	id := Hash([]byte("forged"))
	r.idx.addPack(Hash([]byte("pack")), []PackedBlob{{Type: DataBlob, ID: id, Offset: 0, Length: maxStoredBlob + 1}})
	if _, err := r.LoadBlob(ctx, DataBlob, id); err == nil || !strings.Contains(err.Error(), "invalid stored size") {
		t.Fatalf("forged length: %v", err)
	}
}

// A snapshot that claims far more blocks than its maps hold is refused
// without reserving memory for the claim.
func TestLoadBlockMapForgedBlockCount(t *testing.T) {
	r := newTestRepo(t, newMemBackend(), 64<<10)
	p := &PartitionImage{Blocks: 1 << 50}
	if _, err := r.LoadBlockMap(context.Background(), p); err == nil {
		t.Fatal("a block count without maps was accepted")
	}
}
