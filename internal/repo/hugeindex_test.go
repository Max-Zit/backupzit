package repo

import (
	"bytes"
	"context"
	"testing"
)

// 0.71 S3: an index file larger than any version writes one (planted by
// someone with write access to the storage, or damaged) counts as damaged:
// the repository opens, its packs come from their headers, and the index
// rebuild replaces it.
func TestHugeIndexFileIsDamagedNotFatal(t *testing.T) {
	ctx := context.Background()
	be := newMemBackend()
	r := newTestRepo(t, be, 64<<10, Password("pw"))
	var ids []ID
	for i := range 20 {
		id, _, err := r.SaveBlob(ctx, DataBlob, bytes.Repeat([]byte{byte(i), 3, 9}, 10_000+i))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
		if i == 9 {
			if err := r.Flush(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	idx := be.objects("index/")
	if len(idx) < 2 {
		t.Fatalf("want at least 2 index files, got %d", len(idx))
	}
	var victim string
	biggest := 0
	for n, b := range idx {
		victim = n
		biggest = max(biggest, len(b))
	}
	// Room for the rebuilt index (one file for all packs), not for the
	// padded victim.
	setIndexLimits(t, 0, int64(4*biggest))
	be.objs[victim] = append(append([]byte(nil), idx[victim]...), make([]byte, 8*biggest)...)

	r2, err := Open(ctx, be, Password("pw"))
	if err != nil {
		t.Fatalf("open with a huge index file: %v", err)
	}
	if got := r2.DamagedIndexFiles(); len(got) != 1 || got[0] != victim {
		t.Fatalf("damaged index files: %v, want [%s]", got, victim)
	}
	for _, id := range ids {
		if _, err := r2.LoadBlob(ctx, DataBlob, id); err != nil {
			t.Fatalf("blob %s after recovery: %v", id.Short(), err)
		}
	}
	if rb, err := r2.RebuildIndex(ctx); err != nil || len(rb.Left) != 0 {
		t.Fatal(rb, err)
	}
	if _, ok := be.objs[victim]; ok {
		t.Error("the huge index file is still there")
	}
	r3, err := Open(ctx, be, Password("pw"))
	if err != nil {
		t.Fatal(err)
	}
	if got := r3.DamagedIndexFiles(); len(got) != 0 {
		t.Fatalf("still damaged after rebuild: %v", got)
	}
}
