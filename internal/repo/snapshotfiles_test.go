package repo

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
)

// 0.71 S2, S4, S5: someone with write access to the storage (no key) must
// not be able to stop backups or restores with a file planted in
// snapshots/.

func saveTestSnapshot(t *testing.T, r *Repository) *Snapshot {
	t.Helper()
	ctx := context.Background()
	tree, err := r.SaveTree(ctx, &Tree{})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	sn := &Snapshot{Time: time.Now().UTC(), Hostname: "pc1", Tree: tree}
	if _, err := r.SaveSnapshot(ctx, sn); err != nil {
		t.Fatal(err)
	}
	return sn
}

// S4: a full snapshot ID matches only its own file; a planted "<id>x" no
// longer makes the restore "ambiguous". A short prefix still is.
func TestLoadSnapshotFullIDIsExact(t *testing.T) {
	ctx := context.Background()
	be := newMemBackend()
	r := newTestRepo(t, be, 64<<10, Password("pw"))
	sn := saveTestSnapshot(t, r)
	id := sn.ID.String()
	be.objs["snapshots/"+id+"x"] = []byte("planted")

	got, err := r.LoadSnapshot(ctx, id)
	if err != nil || got.ID != sn.ID {
		t.Fatalf("load by full id: %v %v", got, err)
	}
	if _, err := r.LoadSnapshot(ctx, sn.ID.Short()); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("short prefix with two matches: %v", err)
	}
	other := strings.Repeat("0", 64)
	if _, err := r.LoadSnapshot(ctx, other); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("unknown full id: %v", err)
	}
}

// S5 + S2: a sealed file that is no snapshot (here an index file moved
// into snapshots/: same key, named by its hash) is refused at load. Prune,
// check and repair (ListSnapshots) stay strict; backups that only look for
// an earlier backup (ListReadableSnapshots) skip it and garbage alike.
func TestNoSnapshotFilesAreRefusedAndSkipped(t *testing.T) {
	ctx := context.Background()
	be := newMemBackend()
	r := newTestRepo(t, be, 64<<10, Password("pw"))
	if _, _, err := r.SaveBlob(ctx, DataBlob, bytes.Repeat([]byte("data"), 1000)); err != nil {
		t.Fatal(err)
	}
	sn := saveTestSnapshot(t, r)

	// A sealed JSON object without tree and time.
	fake, err := r.saveJSONFile(ctx, "snapshots", map[string]string{"hostname": "pc1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.LoadSnapshot(ctx, fake.String()); err == nil || !strings.Contains(err.Error(), "not a snapshot") {
		t.Fatalf("sealed object without tree: %v", err)
	}
	// An index file moved into snapshots/.
	for n, b := range be.objects("index/") {
		be.objs["snapshots/"+n[len("index/"):]] = b
	}
	// Garbage.
	be.objs["snapshots/"+strings.Repeat("ab", 32)] = []byte("garbage")

	if _, err := r.ListSnapshots(ctx); err == nil {
		t.Fatal("ListSnapshots accepted files that are no snapshots")
	}
	sns, skipped, err := r.ListReadableSnapshots(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(sns) != 1 || sns[0].ID != sn.ID {
		t.Fatalf("readable snapshots %v, want only %s", sns, sn.ID.Short())
	}
	if len(skipped) < 3 {
		t.Fatalf("skipped %v, want the fake, the index file and the garbage", skipped)
	}

	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := r.ListReadableSnapshots(cctx); err == nil {
		t.Error("an ended context was skipped like a bad file")
	}
}
