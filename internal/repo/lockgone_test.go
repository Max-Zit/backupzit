package repo

import (
	"context"
	"errors"
	"testing"
	"time"
)

// A lock file that is gone is never written again: another host may hold the
// repository by now. Nothing is deleted without it.
func TestLostLockStaysLost(t *testing.T) {
	old := lockLook
	lockLook = time.Millisecond
	defer func() { lockLook = old }()
	oldWait := lockRetryWait
	lockRetryWait = time.Millisecond
	defer func() { lockRetryWait = oldWait }()
	ctx := context.Background()
	be := newMemBackend()
	r, err := Init(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var blob ID
	for i := range 2 {
		data := []byte{byte(i), 1, 2, 3}
		id, _, err := r.SaveBlob(ctx, DataBlob, data)
		if err != nil {
			t.Fatal(err)
		}
		tree, err := r.SaveTree(ctx, &Tree{Nodes: []Node{{Name: "f", Type: "file", Size: 4, Content: []ID{id}}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			blob = id
			if _, err := r.SaveSnapshot(ctx, &Snapshot{Time: time.Now(), Tree: tree}); err != nil {
				t.Fatal(err)
			}
		}
	}
	lose := func() *Lock {
		t.Helper()
		l, err := r.Lock(ctx, true, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := be.Remove(ctx, l.name); err != nil {
			t.Fatal(err)
		}
		return l
	}

	// The storage is away for a moment: that is no lost lock.
	l, err := r.Lock(ctx, true, 0)
	if err != nil {
		t.Fatal(err)
	}
	be.mu.Lock()
	objs := be.objs
	be.objs = map[string][]byte{}
	be.mu.Unlock()
	l.refreshOnce()
	be.mu.Lock()
	be.objs = objs
	be.mu.Unlock()
	if l.refreshOnce(); r.lockHeld(ctx) != nil {
		t.Errorf("after the storage came back: %v", r.lockHeld(ctx))
	}
	_ = l.Unlock()

	l = lose()
	l.refreshOnce()
	if n := len(be.objects("locks/")); n != 0 || !errors.Is(l.Err(), ErrLockLost) {
		t.Errorf("refresh of a lost lock: %d lock files, %v", n, l.Err())
	}
	_ = l.Unlock()

	before := len(be.objects(""))
	l = lose()
	if _, err := r.Prune(ctx, PruneOptions{RepackUnusedRatio: 2}); !errors.Is(err, ErrLockLost) {
		t.Errorf("prune without its lock: %v", err)
	}
	_ = l.Unlock()
	l = lose()
	loc, ok := r.idx.Lookup(BlobHandle{Type: DataBlob, ID: blob})
	if !ok {
		t.Fatal("no pack")
	}
	if _, err := r.DropDamagedPacks(ctx, []ID{loc.Pack}); !errors.Is(err, ErrLockLost) {
		t.Errorf("repair without its lock: %v", err)
	}
	_ = l.Unlock()
	l = lose()
	if _, err := r.RebuildIndexWith(ctx, RebuildOptions{}); !errors.Is(err, ErrLockLost) {
		t.Errorf("new index without its lock: %v", err)
	}
	_ = l.Unlock()
	if n := len(be.objects("")); n != before {
		t.Errorf("%d files on the storage, %d before", n, before)
	}

}
