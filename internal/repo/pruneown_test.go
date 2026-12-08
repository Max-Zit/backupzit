package repo

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// failIndexBackend refuses to store index files while failIndex is set: a
// prune that dies after its repacked pack reached the storage but before the
// new index did.
type failIndexBackend struct {
	*memBackend
	failIndex bool
}

var errIndexDown = errors.New("index upload failed")

func (f *failIndexBackend) Save(ctx context.Context, name string, data []byte) error {
	if f.failIndex && strings.HasPrefix(name, "index/") {
		return errIndexDown
	}
	return f.memBackend.Save(ctx, name, data)
}

// ownPackRepo stores four blobs in one pack, of which a snapshot uses two:
// the pack is half garbage, so prune repacks it.
func ownPackRepo(t *testing.T, mem *memBackend) (used []ID) {
	t.Helper()
	ctx := context.Background()
	r := newTestRepo(t, mem, 64<<10)
	var ids []ID
	for i := 0; i < 4; i++ {
		id, _, err := r.SaveBlob(ctx, DataBlob, randBlob(int64(i)+500, 12<<10))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	used = ids[:2]
	tree, err := r.SaveTree(ctx, &Tree{Nodes: []Node{{Name: "f", Type: NodeFile, Content: used}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := r.SaveSnapshot(ctx, &Snapshot{Time: time.Now(), Tree: tree}); err != nil {
		t.Fatal(err)
	}
	return used
}

func dataPacks(mem *memBackend) map[string]bool {
	out := map[string]bool{}
	for n := range mem.objects("data/") {
		out[n] = true
	}
	return out
}

// An unencrypted repository stores a pack under the hash of its bytes, and
// repacking the same pack again produces the same bytes. A prune that died
// after uploading its repacked pack left it on the storage without an index
// entry; the next prune took it for garbage, repacked the old pack into the
// very same name, and then deleted both: every blob the backups use in them
// was gone.
func TestPruneAfterInterruptedRepackKeepsData(t *testing.T) {
	ctx := context.Background()
	mem := newMemBackend()
	used := ownPackRepo(t, mem)
	before := dataPacks(mem)

	fb := &failIndexBackend{memBackend: mem}
	r1, err := Open(ctx, fb)
	if err != nil {
		t.Fatal(err)
	}
	fb.failIndex = true
	if _, err := r1.Prune(ctx, PruneOptions{}); err == nil {
		t.Fatal("setup: the first prune was meant to fail on the index upload")
	}
	fb.failIndex = false
	if len(dataPacks(mem)) <= len(before) {
		t.Fatalf("setup: the interrupted prune left no new pack (before %d, now %d)", len(before), len(dataPacks(mem)))
	}

	r2, err := Open(ctx, mem)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r2.Prune(ctx, PruneOptions{}); err != nil {
		t.Fatalf("second prune: %v", err)
	}
	r3, err := Open(ctx, mem)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range used {
		if _, err := r3.LoadBlob(ctx, DataBlob, id); err != nil {
			t.Fatalf("blob %s lost after the second prune: %v", id.Short(), err)
		}
	}
}

// Only a prune keeps the list of what it stored: a backup of many packs
// must not hold their names in memory until the agent stops.
func TestWritesRecordedOnlyDuringPrune(t *testing.T) {
	ctx := context.Background()
	mem := newMemBackend()
	ownPackRepo(t, mem)
	r, err := Open(ctx, mem)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, _, err := r.SaveBlob(ctx, DataBlob, randBlob(77, 12<<10)); err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if r.wrote != nil {
		t.Fatalf("a backup recorded %d objects", len(r.wrote))
	}
	if _, err := r.Prune(ctx, PruneOptions{}); err != nil {
		t.Fatal(err)
	}
	if r.wrote != nil {
		t.Fatalf("the list outlived the prune: %d objects", len(r.wrote))
	}
}
