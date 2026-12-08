package repo

import (
	"context"
	"testing"
	"time"
)

// A snapshot file deleted by someone else (a prune or forget of another
// agent or of the console) is not listed again from the cache, its kept copy
// is dropped, and a new one written by someone else is read.
func TestSnapshotCacheFollowsStorage(t *testing.T) {
	ctx := context.Background()
	be := &slowSnapshots{memBackend: newMemBackend()}
	r := newTestRepo(t, be, 1<<20)
	saveSnapshots(t, r, 5)
	sns, err := r.ListSnapshots(ctx)
	if err != nil || len(sns) != 5 {
		t.Fatalf("%d snapshots, %v", len(sns), err)
	}
	names, _ := be.List(ctx, "snapshots")
	if len(r.snapCache) != 5 {
		t.Fatalf("%d files kept", len(r.snapCache))
	}
	// Another writer removes two snapshots and adds one.
	other, err := Open(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names[:2] {
		if err := be.Remove(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := other.SaveSnapshot(ctx, &Snapshot{Time: time.Unix(5000, 0).UTC(), Tree: ID{1}, Hostname: "other", Paths: []string{"/y"}}); err != nil {
		t.Fatal(err)
	}
	sns, err = r.ListSnapshots(ctx)
	if err != nil || len(sns) != 4 {
		t.Fatalf("after the other writer: %d snapshots, %v", len(sns), err)
	}
	gone := map[ID]bool{}
	for _, n := range names[:2] {
		id, _ := ParseID(n[len("snapshots/"):])
		gone[id] = true
	}
	for _, sn := range sns {
		if gone[sn.ID] {
			t.Fatalf("deleted snapshot %s listed from the cache", sn.ID.Short())
		}
	}
	if _, err := r.LoadSnapshot(ctx, names[0][len("snapshots/"):]); err == nil {
		t.Error("a deleted snapshot loads from the cache by its ID")
	}
	r.snapMu.Lock()
	kept, bytes := len(r.snapCache), r.snapBytes
	total := 0
	for _, c := range r.snapCache {
		total += len(c.data)
	}
	r.snapMu.Unlock()
	if kept != 4 || bytes != total {
		t.Errorf("%d files kept (%d bytes, counted %d), want the 4 listed", kept, total, bytes)
	}
}
