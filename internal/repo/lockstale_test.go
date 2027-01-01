package repo

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// pausedWriter is a backup whose machine stood still for two hours after its
// first pack was uploaded; its clock goes on where it was.
func pausedWriter(t *testing.T, ctx context.Context, mem *memBackend) (a *Repository, l *Lock, tree func() ID) {
	t.Helper()
	old := lockLook
	lockLook = time.Millisecond
	t.Cleanup(func() { lockLook = old })
	if _, err := Init(ctx, mem); err != nil {
		t.Fatal(err)
	}
	a, err := Open(ctx, mem)
	if err != nil {
		t.Fatal(err)
	}
	if l, err = a.Lock(ctx, false, 0); err != nil {
		t.Fatal(err)
	}
	id, _, err := a.SaveBlob(ctx, DataBlob, []byte("data of the long backup"))
	if err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	err = errors.Join(a.flushPackLocked(ctx), a.waitUploadsLocked())
	a.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	l.mu.Lock()
	still := l.lastOK.Add(time.Minute)
	l.now = func() time.Time { return still }
	l.mu.Unlock()
	b, _ := json.Marshal(lockFile{Time: time.Now().Add(-2 * time.Hour), Hostname: "a"})
	if err := mem.Save(ctx, l.name, b); err != nil {
		t.Fatal(err)
	}
	return a, l, func() ID {
		tr, err := a.SaveTree(ctx, &Tree{Nodes: []Node{{Name: "f", Type: NodeFile, Size: 23, Content: []ID{id}}}})
		if err != nil {
			t.Fatal(err)
		}
		return tr
	}
}

// A writer that stood still while another client pruned must not save a
// backup whose data is gone (0.88, S1).
func TestPausedWriterLosesItsLock(t *testing.T) {
	ctx := context.Background()
	mem := newMemBackend()
	a, l, tree := pausedWriter(t, ctx, mem)
	defer l.Unlock()
	b, err := Open(ctx, mem)
	if err != nil {
		t.Fatal(err)
	}
	lb, err := b.Lock(ctx, true, 0)
	if err != nil {
		t.Fatal(err)
	}
	st, err := b.Prune(ctx, PruneOptions{})
	if err != nil || st.PacksDeleted != 1 {
		t.Fatalf("prune: %+v %v", st, err)
	}
	_ = lb.Unlock()
	tr := tree()
	if err := a.Flush(ctx); !errors.Is(err, ErrLockLost) {
		t.Errorf("flush after the prune: %v", err)
	}
	if _, err := a.SaveSnapshot(ctx, &Snapshot{Tree: tr, Time: time.Now()}); !errors.Is(err, ErrLockLost) {
		t.Errorf("snapshot after the prune: %v", err)
	}
	if n := len(mem.objects("index/")) + len(mem.objects("snapshots/")); n != 0 {
		t.Errorf("%d index or snapshot files of the lost backup stay", n)
	}
}

// A shared lock leaves stale locks alone: it deletes nothing.
func TestSharedLockKeepsStaleLocks(t *testing.T) {
	ctx := context.Background()
	mem := newMemBackend()
	a, l, tree := pausedWriter(t, ctx, mem)
	defer l.Unlock()
	b, err := Open(ctx, mem)
	if err != nil {
		t.Fatal(err)
	}
	lb, err := b.Lock(ctx, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	_ = lb.Unlock()
	tr := tree()
	if err := a.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SaveSnapshot(ctx, &Snapshot{Tree: tr, Time: time.Now()}); err != nil {
		t.Errorf("nobody pruned: %v", err)
	}
}

// sleepOnSave loses the lock while a file of a kind is written.
type sleepOnSave struct {
	*memBackend
	prefix string
	lock   string
}

func (b *sleepOnSave) Save(ctx context.Context, name string, data []byte) error {
	if b.lock != "" && strings.HasPrefix(name, b.prefix) {
		if err := b.Remove(ctx, b.lock); err != nil {
			return err
		}
		b.lock = ""
	}
	return b.memBackend.Save(ctx, name, data)
}

// The lock goes while the index or the snapshot is uploaded: what was written
// is removed again.
func TestLockLostDuringTheWrite(t *testing.T) {
	old := lockLook
	lockLook = time.Millisecond
	defer func() { lockLook = old }()
	ctx := context.Background()
	for _, prefix := range []string{"index/", "snapshots/"} {
		be := &sleepOnSave{memBackend: newMemBackend(), prefix: prefix}
		r, err := Init(ctx, be)
		if err != nil {
			t.Fatal(err)
		}
		l, err := r.Lock(ctx, false, 0)
		if err != nil {
			t.Fatal(err)
		}
		be.lock = l.name
		tr, err := r.SaveTree(ctx, &Tree{})
		if err != nil {
			t.Fatal(err)
		}
		if err = r.Flush(ctx); err == nil {
			_, err = r.SaveSnapshot(ctx, &Snapshot{Tree: tr, Time: time.Now()})
		}
		if !errors.Is(err, ErrLockLost) {
			t.Errorf("%s: %v", prefix, err)
		}
		if n := len(be.objects(prefix)); n != 0 {
			t.Errorf("%s: %d files stay", prefix, n)
		}
		_ = l.Unlock()
	}
}
