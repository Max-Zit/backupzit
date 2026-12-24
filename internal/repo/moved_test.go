package repo

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
)

// countingBackend counts listings and loads of the index.
type countingBackend struct {
	backend.Backend
	lists, loads atomic.Int32
	// stale: a deleted pack fails like a file handle kept open.
	stale bool
}

func (c *countingBackend) List(ctx context.Context, dir string) ([]string, error) {
	if dir == "index" {
		c.lists.Add(1)
	}
	return c.Backend.List(ctx, dir)
}

func (c *countingBackend) Load(ctx context.Context, name string) ([]byte, error) {
	if strings.HasPrefix(name, "index/") {
		c.loads.Add(1)
	}
	return c.Backend.Load(ctx, name)
}

func (c *countingBackend) LoadRange(ctx context.Context, name string, off int64, n int) ([]byte, error) {
	b, err := c.Backend.LoadRange(ctx, name, off, n)
	if c.stale && errors.Is(err, backend.ErrNotFound) {
		return nil, errors.New("stale file handle")
	}
	return b, err
}

func quickMoves(t *testing.T) {
	old := reloadPause
	reloadPause = time.Millisecond
	t.Cleanup(func() { reloadPause = old })
}

// prunedRepo has a backup of blocks and one of others, in shared packs;
// prune removes the second backup and so stores the kept blocks again.
func prunedRepo(t *testing.T, be backend.Backend) (sn *Snapshot, blocks []ID, prune func()) {
	t.Helper()
	ctx := context.Background()
	w := newTestRepo(t, be, 1<<20)
	rnd := rand.New(rand.NewPCG(1, 2))
	block := func() []byte {
		b := make([]byte, 8192)
		for i := range b {
			b[i] = byte(rnd.Uint32()) // does not compress
		}
		return b
	}
	var others []ID
	for i := range 64 {
		id, _, err := w.SaveBlob(ctx, DataBlob, block())
		if err != nil {
			t.Fatal(err)
		}
		if i%2 == 0 {
			blocks = append(blocks, id)
		} else {
			others = append(others, id)
		}
	}
	save := func(name string, ids []ID) *Snapshot {
		tree, err := w.SaveTree(ctx, &Tree{Nodes: []Node{{Name: name, Type: NodeFile, Content: ids, Size: uint64(8192 * len(ids))}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := w.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		sn := &Snapshot{Time: time.Now(), Tree: tree}
		if sn.ID, err = w.SaveSnapshot(ctx, sn); err != nil {
			t.Fatal(err)
		}
		return sn
	}
	sn = save("kept", blocks)
	other := save("removed", others)
	return sn, blocks, func() {
		t.Helper()
		if err := w.RemoveSnapshot(ctx, other.ID); err != nil {
			t.Fatal(err)
		}
		st, err := w.Prune(ctx, PruneOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if st.PacksRepacked == 0 {
			t.Fatalf("setup: the prune moved nothing: %+v", st)
		}
	}
}

// A reader without a lock goes on reading its backup after a prune by
// another client stored the data in other packs, with one load of the index.
func TestReaderFollowsPrune(t *testing.T) {
	quickMoves(t)
	for _, stale := range []bool{false, true} {
		t.Run(fmt.Sprintf("stale handles %v", stale), func(t *testing.T) {
			ctx := context.Background()
			mem := newMemBackend()
			sn, blocks, prune := prunedRepo(t, mem)
			be := &countingBackend{Backend: mem, stale: stale}
			r, err := Open(ctx, be)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.LoadBlob(ctx, DataBlob, blocks[0]); err != nil {
				t.Fatal(err)
			}
			prune()
			be.lists.Store(0)
			var wg sync.WaitGroup
			for _, id := range blocks {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if _, err := r.LoadBlob(ctx, DataBlob, id); err != nil {
						t.Errorf("block after the prune: %v", err)
					}
				}()
			}
			wg.Wait()
			if _, err := r.LoadTree(ctx, sn.Tree); err != nil {
				t.Errorf("folder list after the prune: %v", err)
			}
			if n := be.lists.Load(); n != 2 { // one look, one load
				t.Errorf("%d listings of the index, want 2", n)
			}
		})
	}
}

// Data that is really gone is an error soon, and does not load the index
// or list it for every block.
func TestLostPackIsNoLoop(t *testing.T) {
	quickMoves(t)
	ctx := context.Background()
	mem := newMemBackend()
	_, blocks, _ := prunedRepo(t, mem)
	be := &countingBackend{Backend: mem}
	r, err := Open(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	packs, _ := mem.List(ctx, "data")
	for _, p := range packs {
		_ = mem.Remove(ctx, p)
	}
	be.lists.Store(0)
	be.loads.Store(0)
	for _, id := range blocks {
		if _, err := r.LoadBlob(ctx, DataBlob, id); !errors.Is(err, backend.ErrNotFound) {
			t.Fatalf("block of a lost pack: %v", err)
		}
		if _, err := r.LoadBlob(ctx, DataBlob, Hash(id[:])); err == nil {
			t.Fatal("a blob nobody stored was read")
		}
	}
	if l, max := be.lists.Load(), int32(len(packs)+1); l > max || be.loads.Load() != 0 {
		t.Errorf("%d listings (at most %d wanted) and %d loads of the index", l, max, be.loads.Load())
	}

	// With a lock no prune can run: nothing is looked at.
	r2, err := Open(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := r2.Lock(ctx, false, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	be.lists.Store(0)
	if _, err := r2.LoadBlob(ctx, DataBlob, blocks[0]); err == nil || be.lists.Load() != 0 {
		t.Errorf("under a lock: %v, %d listings", err, be.lists.Load())
	}
}

// Index files that vanish altogether (a folder not mounted) do not empty
// the index in use.
func TestEmptyIndexListingIsNotTaken(t *testing.T) {
	quickMoves(t)
	ctx := context.Background()
	mem := newMemBackend()
	_, blocks, _ := prunedRepo(t, mem)
	r, err := Open(ctx, mem)
	if err != nil {
		t.Fatal(err)
	}
	n := r.idx.Len()
	for _, dir := range []string{"data", "index"} {
		names, _ := mem.List(ctx, dir)
		for _, p := range names {
			_ = mem.Remove(ctx, p)
		}
	}
	if _, err := r.LoadBlob(ctx, DataBlob, blocks[0]); err == nil {
		t.Error("read from nothing")
	}
	if r.idx.Len() != n {
		t.Errorf("the index has %d blobs, had %d", r.idx.Len(), n)
	}
}
