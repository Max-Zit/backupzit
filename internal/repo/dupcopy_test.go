package repo

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// 0.70 review R2: a blob two packs hold (two backups stored the same new
// data at the same time) is mapped to one of them in memory. When that
// pack is damaged and repair takes it out of the index, the intact copy in
// the other pack must stay indexed: the snapshot is not affected, and a
// later prune keeps the data.
func TestRepairKeepsDuplicateCopy(t *testing.T) {
	ctx := context.Background()
	for try := 0; try < 40; try++ {
		be := newMemBackend()
		r1 := newTestRepo(t, be, 1<<20)
		r2, err := Open(ctx, be)
		if err != nil {
			t.Fatal(err)
		}
		r2.cfg.PackSize = 1 << 20
		x := []byte(fmt.Sprintf("shared data block %d", try))
		other := []byte(fmt.Sprintf("only writer 2 has this %d", try))
		idX, _, _ := r1.SaveBlob(ctx, DataBlob, x)
		if err := r1.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		idO, _, _ := r2.SaveBlob(ctx, DataBlob, other)
		_, _, _ = r2.SaveBlob(ctx, DataBlob, x)
		if err := r2.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		packOf := func(r *Repository, id ID) ID {
			l, _ := r.idx.Lookup(BlobHandle{Type: DataBlob, ID: id})
			return l.Pack
		}
		p1 := packOf(r1, idX)
		tree, err := r1.SaveTree(ctx, &Tree{Nodes: []Node{{Name: "f", Type: NodeFile, Content: []ID{idX}}, {Name: "g", Type: NodeFile, Content: []ID{idO}}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := r1.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := r1.SaveSnapshot(ctx, &Snapshot{Time: time.Now(), Tree: tree}); err != nil {
			t.Fatal(err)
		}
		r, err := Open(ctx, be)
		if err != nil {
			t.Fatal(err)
		}
		if packOf(r, idX) != p1 {
			continue // the in-memory index happened to map x to the intact pack
		}
		be.mu.Lock()
		be.objs[packName(p1)] = []byte("garbage-garbage-garbage")
		be.mu.Unlock()
		dry, err := r.AffectedByPacks(ctx, []ID{p1})
		if err != nil {
			t.Fatal(err)
		}
		if dry.Blobs != 0 || len(dry.Snapshots) != 0 {
			t.Errorf("dry run: %d blobs lost, %d snapshots affected; x has an intact copy", dry.Blobs, len(dry.Snapshots))
		}
		res, err := r.DropDamagedPacks(ctx, []ID{p1})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Snapshots) != 0 {
			t.Errorf("%d snapshots counted as affected", len(res.Snapshots))
		}
		if l, ok := r.idx.Lookup(BlobHandle{Type: DataBlob, ID: idX}); !ok || l.Pack == p1 {
			t.Fatalf("x after the repair: in index %v, pack %v (damaged %v)", ok, l.Pack, p1)
		}
		l, err := r.Lock(ctx, true, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Prune(ctx, PruneOptions{}); err != nil {
			t.Fatal(err)
		}
		_ = l.Unlock()
		r3, err := Open(ctx, be)
		if err != nil {
			t.Fatal(err)
		}
		got, err := r3.LoadBlob(ctx, DataBlob, idX)
		if err != nil || string(got) != string(x) {
			t.Fatalf("x after repair and prune: %q, %v", got, err)
		}
		return
	}
	t.Skip("no layout with x mapped to the damaged pack found")
}
