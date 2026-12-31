package repo

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
)

func randBlobs(n, size int) [][]byte {
	out := make([][]byte, n)
	for i := range out {
		out[i] = make([]byte, size)
		rand.Read(out[i])
	}
	return out
}

func saveFile(t *testing.T, r *Repository, blobs [][]byte) Node {
	t.Helper()
	n := Node{Name: "f", Type: NodeFile}
	for _, b := range blobs {
		id, _, err := r.SaveBlob(context.Background(), DataBlob, b)
		if err != nil {
			t.Fatal(err)
		}
		n.Content = append(n.Content, id)
		n.Size += uint64(len(b))
	}
	return n
}

func lostBlocks(r *Repository, n Node) (lost int) {
	for _, id := range n.Content {
		if _, err := r.LoadBlob(context.Background(), DataBlob, id); err != nil {
			lost++
		}
	}
	return lost
}

// missingPacks counts packs the index names that are not on the storage.
func missingPacks(t *testing.T, be backend.Backend) (n int) {
	t.Helper()
	r, err := Open(context.Background(), be, Password("b"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for p := range r.idx.Packs() {
		if _, err := be.Size(context.Background(), packName(p)); errors.Is(err, backend.ErrNotFound) {
			n++
		}
	}
	return n
}

// A computer that slept through its lock must not list packs that another
// client pruned meanwhile: the next backup would take them for stored.
func TestNoIndexAfterLostLock(t *testing.T) {
	ctx := context.Background()
	db := newMemBackend()
	a, err := Init(ctx, db, Password("b"))
	if err != nil {
		t.Fatal(err)
	}
	la, err := a.Lock(ctx, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	big := randBlobs(40, 1<<20)
	n := saveFile(t, a, big)
	a.mu.Lock()
	_ = a.waitUploadsLocked()
	waiting := len(a.unindexed)
	a.mu.Unlock()
	if waiting == 0 {
		t.Fatal("no uploaded pack waits for its index: the test does not reach the case")
	}
	// Asleep for 40 minutes; another client prunes.
	lf := la.info
	lf.Time = time.Now().Add(-40 * time.Minute)
	b, _ := json.Marshal(lf)
	if err := db.Save(ctx, la.name, b); err != nil {
		t.Fatal(err)
	}
	la.mu.Lock()
	la.lastOK = time.Now().Add(-40 * time.Minute)
	la.mu.Unlock()
	p, err := Open(ctx, db, Password("b"))
	if err != nil {
		t.Fatal(err)
	}
	lp, err := p.Lock(ctx, true, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Prune(ctx, PruneOptions{}); err != nil {
		t.Fatal(err)
	}
	lp.Unlock()
	p.Close()
	// Awake again.
	if err := a.Flush(ctx); !errors.Is(err, ErrLockLost) {
		t.Fatalf("flush after the lost lock: %v", err)
	}
	if err := a.UploadErr(); !errors.Is(err, ErrLockLost) {
		t.Errorf("the run goes on after the lost lock: %v", err)
	}
	la.Unlock()
	a.Close()
	if m := missingPacks(t, db); m > 0 {
		t.Errorf("the index names %d packs that are gone", m)
	}
	a, err = Open(ctx, db, Password("b"))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	n = saveFile(t, a, big)
	if err := a.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if lost := lostBlocks(a, n); lost > 0 {
		t.Errorf("the next backup has %d unreadable blocks", lost)
	}
}

// A copy that met damaged data halfway leaves uploaded packs behind; the
// prune of the same run must not delete them and then list them.
func TestPruneAfterHalfCopy(t *testing.T) {
	ctx := context.Background()
	sb, db := newMemBackend(), newMemBackend()
	src, err := Init(ctx, sb, Password("a"))
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := Init(ctx, db, Password("b"))
	if err != nil {
		t.Fatal(err)
	}
	day := 0
	save := func(blobs [][]byte) *Snapshot {
		day++
		tr, err := src.SaveTree(ctx, &Tree{Nodes: []Node{saveFile(t, src, blobs)}})
		if err != nil {
			t.Fatal(err)
		}
		if err := src.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		sn := &Snapshot{Time: time.Now().Add(time.Duration(day-10) * 24 * time.Hour), Tree: tr, Tags: []string{"job:1"}}
		if _, err := src.SaveSnapshot(ctx, sn); err != nil {
			t.Fatal(err)
		}
		return sn
	}
	s1 := save(randBlobs(1, 1000))
	big, bad := randBlobs(40, 1<<20), randBlobs(1, 5000)[0]
	s2 := save(append(append([][]byte{}, big...), bad))
	loc, _ := src.idx.Lookup(BlobHandle{DataBlob, Hash(bad)})
	sb.objs[packName(loc.Pack)][int(loc.Offset)+100] ^= 0xff
	st, copied, err := Copy(ctx, src, dst, []*Snapshot{s1, s2}, []string{"job:8"}, &CopyOptions{JobTag: "job:8"})
	if err != nil || len(copied) != 1 || len(st.Unreadable) != 1 {
		t.Fatalf("first copy: %d copied, %+v, %v", len(copied), st, err)
	}
	l, err := dst.Lock(ctx, true, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dst.Prune(ctx, PruneOptions{}); err != nil {
		t.Fatal(err)
	}
	l.Unlock()
	dst.Close()
	if m := missingPacks(t, db); m > 0 {
		t.Errorf("the index names %d packs that are gone", m)
	}
	if dst, err = Open(ctx, db, Password("b")); err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	s3 := save(append(append([][]byte{}, big...), randBlobs(1, 3000)...))
	if _, copied, err = Copy(ctx, src, dst, []*Snapshot{s3}, []string{"job:8"}, &CopyOptions{JobTag: "job:8"}); err != nil || len(copied) != 1 {
		t.Fatalf("second copy: %d %v", len(copied), err)
	}
	tr, err := dst.LoadTree(ctx, copied[0].Tree)
	if err != nil {
		t.Fatal(err)
	}
	if lost := lostBlocks(dst, tr.Nodes[0]); lost > 0 {
		t.Errorf("the second copy has %d unreadable blocks", lost)
	}
}
