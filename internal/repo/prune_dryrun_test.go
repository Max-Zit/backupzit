package repo

import (
	"context"
	"reflect"
	"testing"
	"time"
)

// #98: a dry run of prune writes and deletes nothing and frees what the
// real prune then frees; Without counts snapshots as removed; packs no index
// lists count with their size on the storage.
func TestPruneDryRun(t *testing.T) {
	ctx := context.Background()
	be := newMemBackend()
	r, err := Init(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	r.cfg.PackSize = 64 << 10
	snap := func(seed int64) ID {
		t.Helper()
		var ids []ID
		for i := range 8 {
			id, _, err := r.SaveBlob(ctx, DataBlob, randBlob(seed*100+int64(i), 12<<10))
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
		sid, err := r.SaveSnapshot(ctx, &Snapshot{Time: time.Now(), Tree: tree})
		if err != nil {
			t.Fatal(err)
		}
		return sid
	}
	first, _ := snap(1), snap(2)
	// What a failed backup leaves: a pack the index does not list.
	if _, _, err := r.SaveBlob(ctx, DataBlob, randBlob(999, 80<<10)); err != nil {
		t.Fatal(err)
	}
	r.waitUploads()
	r2, err := Open(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	before := copyObjects(be)

	st, err := r2.Prune(ctx, PruneOptions{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if st.PacksDeleted != 1 || st.BytesFreed < 80<<10 {
		t.Errorf("dry run: %+v, want the unindexed pack with its size", st)
	}
	without, err := r2.Prune(ctx, PruneOptions{DryRun: true, Without: []ID{first}})
	if err != nil {
		t.Fatal(err)
	}
	if without.Snapshots != 1 || without.BytesFreed <= st.BytesFreed+90<<10 {
		t.Errorf("dry run without the first snapshot: %+v (with it: %+v)", without, st)
	}
	if !reflect.DeepEqual(copyObjects(be), before) {
		t.Fatal("a dry run changed the storage")
	}
	if _, err := r2.Prune(ctx, PruneOptions{Without: []ID{first}}); err == nil {
		t.Error("Without was taken by a real prune")
	}

	// The real prune after removing the snapshot frees what the dry run said.
	if err := r2.RemoveSnapshot(ctx, first); err != nil {
		t.Fatal(err)
	}
	done, err := r2.Prune(ctx, PruneOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if done.BytesFreed != without.BytesFreed || done.PacksDeleted+done.PacksRepacked != without.PacksDeleted+without.PacksRepacked {
		t.Errorf("real prune %+v, dry run said %+v", done, without)
	}
}
