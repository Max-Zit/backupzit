package repo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
)

// Folder lists (tree blobs) are small, a few hundred bytes each, and a
// backup writes them next to each other. Reading each with its own ranged
// request made walks of large backups (lock extension, restore test, prune)
// send one request per folder: on Backblaze B2 ~1 million files ran into
// "too many requests" (#155). A tree that is not cached is therefore read
// together with the tree blobs around it in its pack (one request for a
// run of them), and those are kept in a small cache that LoadTree uses.
// The cache holds the bytes as stored: every hit is decrypted, decompressed
// and checked against its hash like a fresh read.

// treeRunGap is the most bytes of other blobs between two tree blobs that
// are still read along (data chunks are far larger, so a run does not read
// through file content).
const treeRunGap = 64 << 10

// treeRunMax bounds one read of a run of tree blobs (a variable for tests).
var treeRunMax int64 = 2 << 20

// treeCacheMax bounds the stored bytes of tree blobs cached per repository
// (a variable for tests).
var treeCacheMax = 32 << 20

type treeCache struct {
	mu      sync.Mutex
	entries map[ID]cachedTree
	order   []ID // oldest first
	bytes   int
	flights map[treeRunKey]*treeFlight
}

type cachedTree struct {
	stored []byte
	raw    uint32
}

// treeRunKey names a run of tree blobs by its pack and first offset.
type treeRunKey struct {
	pack ID
	off  uint32
}

// treeFlight is a run being read; done is closed when err is set and the
// run's trees are cached.
type treeFlight struct {
	done chan struct{}
	err  error
}

func (c *treeCache) get(id ID) (cachedTree, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[id]
	return e, ok
}

func (c *treeCache) drop(id ID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.entries[id]; ok {
		c.bytes -= len(e.stored)
		delete(c.entries, id)
		// Its slot in order too: left there, it would evict the entry
		// when the tree is cached again, ahead of its turn.
		if i := slices.Index(c.order, id); i >= 0 {
			c.order = slices.Delete(c.order, i, i+1)
		}
	}
}

// put caches a tree blob, dropping the oldest ones beyond treeCacheMax.
func (c *treeCache) put(id ID, stored []byte, raw uint32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(stored) > treeCacheMax {
		return
	}
	if _, ok := c.entries[id]; ok {
		return
	}
	if c.entries == nil {
		c.entries = map[ID]cachedTree{}
	}
	for c.bytes+len(stored) > treeCacheMax && len(c.order) > 0 {
		old := c.order[0]
		c.order = c.order[1:]
		if e, ok := c.entries[old]; ok {
			c.bytes -= len(e.stored)
			delete(c.entries, old)
		}
	}
	c.entries[id] = cachedTree{stored: stored, raw: raw}
	c.order = append(c.order, id)
	c.bytes += len(stored)
}

// join returns the flight reading run k and whether the caller is the one
// to read it (it must then call land).
func (c *treeCache) join(k treeRunKey) (*treeFlight, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if f, ok := c.flights[k]; ok {
		return f, false
	}
	if c.flights == nil {
		c.flights = map[treeRunKey]*treeFlight{}
	}
	f := &treeFlight{done: make(chan struct{})}
	c.flights[k] = f
	return f, true
}

func (c *treeCache) land(k treeRunKey, f *treeFlight, err error) {
	c.mu.Lock()
	delete(c.flights, k)
	c.mu.Unlock()
	f.err = err
	close(f.done)
}

// treeRun returns the run of tree blobs of loc's pack that holds the blob
// at loc: neighbours at most treeRunGap apart, at most treeRunMax bytes in
// all. Runs are cut the same way for every blob of the pack, so readers of
// different blobs of one run share one read. ok is false when loc is not
// among the pack's trees.
func treeRun(trees []PackedBlob, id ID, loc Location) (run []PackedBlob, ok bool) {
	start := 0
	var end int64 // end of the run so far
	for i, b := range trees {
		off, n := int64(b.Offset), int64(b.Length)
		if i > start && (off < end || off-end > treeRunGap || off+n-int64(trees[start].Offset) > treeRunMax) {
			if found := findTree(trees[start:i], id, loc); found {
				return trees[start:i], true
			}
			start = i
		}
		end = off + n
	}
	if len(trees) > 0 && findTree(trees[start:], id, loc) {
		return trees[start:], true
	}
	return nil, false
}

func findTree(run []PackedBlob, id ID, loc Location) bool {
	for _, b := range run {
		if b.ID == id && b.Offset == loc.Offset && b.Length == loc.Length && b.Raw == loc.Raw {
			return true
		}
	}
	return false
}

// loadTreeBlob is LoadBlob for tree blobs, through the cache.
func (r *Repository) loadTreeBlob(ctx context.Context, id ID) ([]byte, error) {
	h := BlobHandle{Type: TreeBlob, ID: id}
	return r.followMoved(ctx, h, func() ([]byte, error) { return r.loadTreeBlobAt(ctx, h) })
}

// loadTreeBlobAt is loadTreeBlob at the place the index names.
func (r *Repository) loadTreeBlobAt(ctx context.Context, h BlobHandle) ([]byte, error) {
	id := h.ID
	if b, ok := r.cachedTree(id); ok {
		return b, nil
	}
	loc, err := r.locate(h)
	if err != nil {
		return nil, err
	}
	run, ok := treeRun(r.idx.packTrees(loc.Pack), id, loc)
	if !ok || len(run) < 2 {
		return r.readBlobAt(ctx, h, loc)
	}
	k := treeRunKey{loc.Pack, run[0].Offset}
	f, leader := r.trees.join(k)
	if !leader {
		select {
		case <-f.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if b, ok := r.cachedTree(id); ok {
			return b, nil
		}
		// The run failed (or only the leader's context ended), or the tree
		// left the cache already: read it alone. A failed read of the run
		// (an error on the larger range, a short read) does not fail every
		// reader of the run.
		return r.readBlobAt(ctx, h, loc)
	}
	// A reader of the same run may have finished between the cache check
	// above and join: it fills the cache before it lands, so look again
	// before reading the run a second time.
	if b, ok := r.cachedTree(id); ok {
		r.trees.land(k, f, nil)
		return b, nil
	}
	b, err := r.readTreeRun(ctx, id, loc, run)
	r.trees.land(k, f, err)
	if err != nil && ctx.Err() == nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		// The run could not be read: the leader's own blob alone, as
		// without the cache.
		return r.readBlobAt(ctx, h, loc)
	}
	return b, err
}

// readTreeRun reads a run of tree blobs with one request, caches them and
// returns the decoded blob id.
func (r *Repository) readTreeRun(ctx context.Context, id ID, loc Location, run []PackedBlob) ([]byte, error) {
	first, last := run[0], run[len(run)-1]
	off := int64(first.Offset)
	n := int64(last.Offset) + int64(last.Length) - off
	span, err := r.be.LoadRange(ctx, packName(loc.Pack), off, int(n))
	if err != nil {
		return nil, blobStorageError{err}
	}
	if int64(len(span)) != n {
		return nil, fmt.Errorf("tree blob %s: read %d of %d bytes", id.Short(), len(span), n)
	}
	var stored []byte
	for _, b := range run {
		s := span[int64(b.Offset)-off : int64(b.Offset)-off+int64(b.Length)]
		if b.ID == id && b.Offset == loc.Offset {
			stored = s
		}
		r.trees.put(b.ID, bytes.Clone(s), b.Raw)
	}
	return r.decodeBlob(id, TreeBlob, stored, loc.Raw)
}

// cachedTree returns a cached tree blob, verified like a fresh read. A
// blob the index no longer lists (pruned, or dropped by a repair) is not
// served from the cache.
func (r *Repository) cachedTree(id ID) ([]byte, bool) {
	e, ok := r.trees.get(id)
	if !ok || !r.idx.Has(BlobHandle{Type: TreeBlob, ID: id}) {
		return nil, false
	}
	b, err := r.decodeBlob(id, TreeBlob, e.stored, e.raw)
	if err != nil {
		r.trees.drop(id)
		return nil, false
	}
	return b, true
}
