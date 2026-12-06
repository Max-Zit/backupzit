package repo

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func guardRepo(t *testing.T, mem *memBackend) (*Repository, []ID) {
	t.Helper()
	ctx := context.Background()
	r := newTestRepo(t, mem, 64<<10)
	var ids []ID
	for i := 0; i < 3; i++ {
		id, _, err := r.SaveBlob(ctx, DataBlob, randBlob(int64(i)+900, 12<<10))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	tree, err := r.SaveTree(ctx, &Tree{Nodes: []Node{{Name: "f", Type: NodeFile, Content: ids}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := r.SaveSnapshot(ctx, &Snapshot{Time: time.Now(), Tree: tree}); err != nil {
		t.Fatal(err)
	}
	return r, ids
}

// Repair drops packs from the index and deletes the old index files; with the
// exclusive lock lost it must not, as prune does not: a backup may have
// started and write to packs those files list.
func TestDropDamagedPacksStopsWithALostLock(t *testing.T) {
	ctx := context.Background()
	mem := newMemBackend()
	guardRepo(t, mem)
	r, err := Open(ctx, mem)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	l, err := r.Lock(ctx, true, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Unlock()
	var packs []ID
	r.idx.Each(func(h BlobHandle, loc Location) {
		if h.Type == DataBlob && len(packs) == 0 {
			packs = append(packs, loc.Pack)
		}
	})
	indexBefore := len(mem.objects("index/"))
	later := time.Now().Add(lockLostAge + time.Minute)
	l.now = func() time.Time { return later }
	if _, err := r.DropDamagedPacks(ctx, packs); !errors.Is(err, ErrLockLost) {
		t.Fatalf("DropDamagedPacks with a lost lock: %v", err)
	}
	l.now = nil
	if n := len(mem.objects("index/")); n != indexBefore {
		t.Errorf("index files: %d, were %d", n, indexBefore)
	}
}

// An index entry (unencrypted repositories: anyone with write access can
// change it) that names a huge length is refused before a buffer of that size
// is allocated.
type rangeSpy struct {
	*memBackend
	biggest int
}

func (s *rangeSpy) LoadRange(ctx context.Context, name string, off int64, n int) ([]byte, error) {
	s.biggest = max(s.biggest, n)
	return s.memBackend.LoadRange(ctx, name, off, n)
}

func TestLoadBlobRefusesAnImplausibleLength(t *testing.T) {
	ctx := context.Background()
	mem := newMemBackend()
	_, ids := guardRepo(t, mem)
	spy := &rangeSpy{memBackend: mem}
	r, err := Open(ctx, spy)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	h := BlobHandle{Type: DataBlob, ID: ids[0]}
	loc, ok := r.idx.Lookup(h)
	if !ok {
		t.Fatal("setup: blob not indexed")
	}
	loc.Length = 0xFFFFFFF0
	r.idx.mu.Lock()
	r.idx.blobs[h] = loc
	r.idx.mu.Unlock()
	spy.biggest = 0
	_, err = r.LoadBlob(ctx, DataBlob, ids[0])
	if err == nil || !strings.Contains(err.Error(), "more than any blob") {
		t.Fatalf("LoadBlob with a 4 GiB length: %v", err)
	}
	if spy.biggest != 0 {
		t.Errorf("the storage was asked for %d bytes", spy.biggest)
	}
}
