package repo

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
)

// buildTreePack saves a snapshot of a root folder with 2*half sub folders
// of 3 sub folders each (one file each) into one pack; a large incompressible
// file between the two halves splits the pack's trees into two runs.
func buildTreePack(t *testing.T, r *Repository, half int) (*Snapshot, int) {
	t.Helper()
	ctx := context.Background()
	trees := 0
	tree := func(nodes ...Node) ID {
		id, err := r.SaveTree(ctx, &Tree{Nodes: nodes})
		if err != nil {
			t.Fatal(err)
		}
		trees++
		return id
	}
	folder := func(i int) Node {
		var subs []Node
		for j := 0; j < 3; j++ {
			c, _, err := r.SaveBlob(ctx, DataBlob, []byte(fmt.Sprint("content-", i, "-", j)))
			if err != nil {
				t.Fatal(err)
			}
			leaf := tree(Node{Name: "f.txt", Type: NodeFile, Size: 12, Content: []ID{c}})
			subs = append(subs, Node{Name: fmt.Sprint("s", j), Type: NodeDir, Subtree: &leaf})
		}
		id := tree(subs...)
		return Node{Name: fmt.Sprintf("d%04d", i), Type: NodeDir, Subtree: &id}
	}
	var top []Node
	for i := 0; i < half; i++ {
		top = append(top, folder(i))
	}
	big := make([]byte, 1<<20)
	if _, err := rand.Read(big); err != nil {
		t.Fatal(err)
	}
	bigID, _, err := r.SaveBlob(ctx, DataBlob, big)
	if err != nil {
		t.Fatal(err)
	}
	top = append(top, Node{Name: "big", Type: NodeFile, Size: uint64(len(big)), Content: []ID{bigID}})
	for i := half; i < 2*half; i++ {
		top = append(top, folder(i))
	}
	root := tree(top...)
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	sn := &Snapshot{Time: time.Now(), Hostname: "h", Tree: root}
	if _, err := r.SaveSnapshot(ctx, sn); err != nil {
		t.Fatal(err)
	}
	return sn, trees
}

func (o *objectStore) packReads() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := 0
	for name, c := range o.reads {
		if strings.HasPrefix(name, "data/") {
			n += c
		}
	}
	return n
}

// A walk of many folder lists in one pack reads the pack's runs of tree
// blobs once each (#155: one ranged read per folder ran into "too many
// requests" on Backblaze B2), also with several readers at once, and finds
// the same blobs.
func TestTreeWalkReadsRunsOnce(t *testing.T) {
	local, err := backend.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w := newTestRepo(t, local, 16<<20)
	sn, trees := buildTreePack(t, w, 60)
	_ = w.Close()

	ctx := context.Background()
	open := func() (*Repository, *objectStore) {
		l, err := backend.OpenLocal(local.Location())
		if err != nil {
			t.Fatal(err)
		}
		be := &objectStore{Backend: l}
		r, err := Open(ctx, be)
		if err != nil {
			t.Fatal(err)
		}
		return r, be
	}
	ref, _ := open()
	want, err := blobsOfOneByOne(ctx, ref, []*Snapshot{sn})
	if err != nil {
		t.Fatal(err)
	}
	_ = ref.Close()

	r, be := open()
	defer r.Close()
	if r.Concurrency() < 2 {
		t.Fatalf("concurrency %d", r.Concurrency())
	}
	got, err := r.BlobsOf(ctx, []*Snapshot{sn})
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(got, want) {
		t.Fatalf("BlobsOf found %d blobs, the one-by-one walk %d", len(got), len(want))
	}
	// Two runs: the trees before the large file and those after it.
	if n := be.packReads(); n != 2 {
		t.Errorf("%d pack reads for %d trees, want 2 (one per run of tree blobs)", n, trees)
	}
	// A second walk is served from the cache.
	if _, err := r.BlobsOf(ctx, []*Snapshot{sn}); err != nil {
		t.Fatal(err)
	}
	if n := be.packReads(); n != 2 {
		t.Errorf("%d pack reads after a second walk, want still 2", n)
	}
}

// The cache stays within its bound, and a walk is still complete (trees
// that left the cache are read again).
func TestTreeCacheBounded(t *testing.T) {
	old := treeCacheMax
	treeCacheMax = 2 << 10
	t.Cleanup(func() { treeCacheMax = old })
	local, err := backend.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	be := &objectStore{Backend: local}
	r := newTestRepo(t, be, 16<<20)
	defer r.Close()
	sn, _ := buildTreePack(t, r, 30)
	ctx := context.Background()
	want, err := blobsOfOneByOne(ctx, r, []*Snapshot{sn})
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.BlobsOf(ctx, []*Snapshot{sn})
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(got, want) {
		t.Fatalf("BlobsOf found %d blobs, want %d", len(got), len(want))
	}
	r.trees.mu.Lock()
	n, entries := r.trees.bytes, len(r.trees.entries)
	r.trees.mu.Unlock()
	if n > treeCacheMax || entries == 0 {
		t.Errorf("cache holds %d bytes in %d trees, bound %d", n, entries, treeCacheMax)
	}
}

// A cached tree is verified like a fresh read: damaged cached bytes are
// dropped and the tree is read from the storage; a tree the index no
// longer lists is not served from the cache.
func TestTreeCacheVerifiesHits(t *testing.T) {
	local, err := backend.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	be := &objectStore{Backend: local}
	r := newTestRepo(t, be, 16<<20)
	defer r.Close()
	sn, _ := buildTreePack(t, r, 2)
	ctx := context.Background()
	want, err := r.LoadTree(ctx, sn.Tree)
	if err != nil {
		t.Fatal(err)
	}
	e, ok := r.trees.get(sn.Tree)
	if !ok {
		t.Fatal("root tree not cached after reading its run")
	}
	bad := append([]byte(nil), e.stored...)
	bad[len(bad)/2] ^= 0xff
	r.trees.mu.Lock()
	r.trees.entries[sn.Tree] = cachedTree{stored: bad, raw: e.raw}
	r.trees.mu.Unlock()
	before := be.packReads()
	got, err := r.LoadTree(ctx, sn.Tree)
	if err != nil {
		t.Fatalf("damaged cache entry not read again: %v", err)
	}
	if len(got.Nodes) != len(want.Nodes) || got.Nodes[0].Name != want.Nodes[0].Name {
		t.Fatal("wrong tree after a damaged cache entry")
	}
	if be.packReads() == before {
		t.Error("the tree was not read from the storage again")
	}

	// Not in the index (a new, empty one: as after a prune): not served.
	r.idx = newIndex()
	if _, err := r.LoadTree(ctx, sn.Tree); err == nil || !strings.Contains(err.Error(), "not found in index") {
		t.Fatalf("tree served from the cache without an index entry: %v", err)
	}
}

func TestTreeRun(t *testing.T) {
	old := treeRunMax
	treeRunMax = 1000
	t.Cleanup(func() { treeRunMax = old })
	id := func(i byte) ID { return ID{i} }
	pb := func(i byte, off, n uint32) PackedBlob {
		return PackedBlob{Type: TreeBlob, ID: id(i), Offset: off, Length: n}
	}
	trees := []PackedBlob{
		pb(1, 0, 100), pb(2, 100, 100), pb(3, 250, 50), // gaps 0 and 50
		pb(4, 300+treeRunGap+1, 100),   // gap too large: new run
		pb(5, 300+treeRunGap+101, 600), // still fits (700 bytes)
		pb(6, 300+treeRunGap+701, 400), // beyond treeRunMax: new run
		pb(7, 300+treeRunGap+900, 10),  // overlaps 6: new run
	}
	loc := func(b PackedBlob) Location { return Location{Offset: b.Offset, Length: b.Length, Raw: b.Raw} }
	for _, c := range []struct {
		blob byte
		want []byte
	}{
		{1, []byte{1, 2, 3}}, {3, []byte{1, 2, 3}},
		{4, []byte{4, 5}}, {5, []byte{4, 5}},
		{6, []byte{6}}, {7, []byte{7}},
	} {
		b := trees[c.blob-1]
		run, ok := treeRun(trees, b.ID, loc(b))
		if !ok {
			t.Errorf("blob %d: not found", c.blob)
			continue
		}
		var got []byte
		for _, x := range run {
			got = append(got, x.ID[0])
		}
		if string(got) != string(c.want) {
			t.Errorf("blob %d: run %v, want %v", c.blob, got, c.want)
		}
	}
	// A location that is not the pack's own entry (another copy) is not
	// read along.
	if _, ok := treeRun(trees, id(2), Location{Offset: 999, Length: 100}); ok {
		t.Error("blob at another offset found")
	}
	if _, ok := treeRun(nil, id(1), Location{}); ok {
		t.Error("found in an empty pack")
	}
}

// runFailStore fails (or cuts short) every read that spans more than one
// tree blob, and serves single blobs.
type runFailStore struct {
	*objectStore
	short bool
	mu    sync.Mutex
	trees map[string][]PackedBlob
	runs  int
}

func (s *runFailStore) LoadRange(ctx context.Context, name string, off int64, n int) ([]byte, error) {
	s.mu.Lock()
	inside := 0
	for _, b := range s.trees[name] {
		if int64(b.Offset) >= off && int64(b.Offset)+int64(b.Length) <= off+int64(n) {
			inside++
		}
	}
	if inside > 1 {
		s.runs++
	}
	s.mu.Unlock()
	if inside <= 1 {
		return s.objectStore.LoadRange(ctx, name, off, n)
	}
	if !s.short {
		return nil, errors.New("range not satisfiable")
	}
	b, err := s.objectStore.LoadRange(ctx, name, off, n)
	if err != nil {
		return nil, err
	}
	return b[:len(b)/2], nil
}

// A run of tree blobs that cannot be read (an error on the larger range,
// a short read) does not fail the walk: the reader of the run and those
// that waited for it read their blobs alone.
func TestTreeRunFailureFallsBackToSingleBlobs(t *testing.T) {
	for _, short := range []bool{false, true} {
		t.Run(fmt.Sprint("short=", short), func(t *testing.T) {
			local, err := backend.OpenLocal(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			w := newTestRepo(t, local, 16<<20)
			sn, _ := buildTreePack(t, w, 30)
			ctx := context.Background()
			want, err := blobsOfOneByOne(ctx, w, []*Snapshot{sn})
			if err != nil {
				t.Fatal(err)
			}
			_ = w.Close()

			l, err := backend.OpenLocal(local.Location())
			if err != nil {
				t.Fatal(err)
			}
			be := &runFailStore{objectStore: &objectStore{Backend: l}, short: short}
			r, err := Open(ctx, be)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			trees := map[string][]PackedBlob{}
			r.idx.mu.RLock()
			for pack, pt := range r.idx.trees {
				trees[packName(pack)] = pt
			}
			r.idx.mu.RUnlock()
			be.mu.Lock()
			be.trees = trees
			be.mu.Unlock()

			got, err := r.BlobsOf(ctx, []*Snapshot{sn})
			if err != nil {
				t.Fatalf("walk failed with the run reads failing: %v", err)
			}
			if !maps.Equal(got, want) {
				t.Fatalf("BlobsOf found %d blobs, want %d", len(got), len(want))
			}
			be.mu.Lock()
			runs := be.runs
			be.mu.Unlock()
			if runs == 0 {
				t.Fatal("no run of tree blobs was read: the test does not test the fallback")
			}
		})
	}
}

// A tree dropped from the cache (damaged when read) and cached again keeps
// its new place in the eviction order: its old slot is gone (0.76 F6).
func TestTreeCacheDropLeavesNoSlot(t *testing.T) {
	old := treeCacheMax
	treeCacheMax = 30
	t.Cleanup(func() { treeCacheMax = old })
	var c treeCache
	a, b, x, y := ID{1}, ID{2}, ID{3}, ID{4}
	ten := make([]byte, 10)
	c.put(a, ten, 0)
	c.put(b, ten, 0)
	c.drop(a)
	c.put(a, ten, 0) // now newer than b
	c.put(x, ten, 0)
	c.put(y, ten, 0) // evicts the oldest: b
	if _, ok := c.get(a); !ok {
		t.Error("the tree cached again was evicted by its stale slot")
	}
	if _, ok := c.get(b); ok {
		t.Error("the oldest tree was kept")
	}
	if len(c.order) != len(c.entries) || c.bytes != 30 {
		t.Errorf("order %d slots for %d entries, %d bytes", len(c.order), len(c.entries), c.bytes)
	}
}
