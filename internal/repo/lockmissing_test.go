package repo

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
)

// A lock file that is gone (an SFTP server that cannot replace files, and a
// connection that broke between the delete and the rename) stops the backup
// before its snapshot is saved: somebody may have pruned meanwhile (0.84, S7).
func TestSnapshotNeedsItsLock(t *testing.T) {
	old := lockLook
	lockLook = time.Millisecond
	defer func() { lockLook = old }()
	ctx := context.Background()
	mem := newMemBackend()
	r, err := Init(ctx, mem)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := r.Lock(ctx, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	id, err := r.SaveTree(ctx, &Tree{})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := r.SaveSnapshot(ctx, &Snapshot{Tree: id, Time: time.Now()}); err != nil {
		t.Fatalf("with its lock: %v", err)
	}
	for n := range mem.objects("locks/") {
		if err := mem.Remove(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.SaveSnapshot(ctx, &Snapshot{Tree: id, Time: time.Now().Add(time.Second)}); !errors.Is(err, ErrLockLost) {
		t.Errorf("without its lock: %v", err)
	}
}

// onceBadHeader answers the first read of some packs with garbage.
type onceBadHeader struct {
	*memBackend
	bad map[string]bool // still to be answered badly once
}

func (b *onceBadHeader) LoadRange(ctx context.Context, name string, off int64, n int) ([]byte, error) {
	out, err := b.memBackend.LoadRange(ctx, name, off, n)
	if err == nil && b.bad[name] {
		delete(b.bad, name)
		return make([]byte, len(out)), nil
	}
	return out, err
}

// One bad answer for the header of a pack that is not in the index is no proof
// of damage: the pack holds the only copy of a backup's data (0.84, S8).
func TestPruneReadsAPackHeaderAgain(t *testing.T) {
	old := DefaultRetryPause
	DefaultRetryPause = time.Millisecond
	defer func() { DefaultRetryPause = old }()
	ctx := context.Background()
	mem := newMemBackend()
	_, second := unindexedRepo(t, mem)
	r, err := Open(ctx, mem)
	if err != nil {
		t.Fatal(err)
	}
	bad := map[string]bool{}
	for _, p := range second {
		bad[packName(p)] = true
	}
	r.be = &onceBadHeader{memBackend: mem, bad: bad}
	st, err := r.Prune(ctx, PruneOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if st.PacksRestored != len(second) || len(bad) != 0 {
		t.Errorf("restored %d of %d, not asked badly: %d", st.PacksRestored, len(second), len(bad))
	}
	for _, p := range second {
		if _, ok := mem.objs[packName(p)]; !ok {
			t.Errorf("pack %s was deleted after one bad answer", p.Short())
		}
	}
}

func TestTreeLost(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, c := range []struct {
		err  error
		lost bool
	}{
		{nil, false}, {ctx.Err(), false}, {fmt.Errorf("x: %w", blobStorageError{errors.New("timeout")}), false},
		{blobStorageError{backend.ErrNotFound}, true}, {errors.New("tree blob abc not found in index"), true},
	} {
		if TreeLost(c.err) != c.lost {
			t.Errorf("%v: %v", c.err, !c.lost)
		}
	}
}
