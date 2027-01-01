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
		r, err := Init(ctx, be, Password("secret"))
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

// stale puts a lock of a client that stood still for two hours.
func stale(t *testing.T, mem *memBackend, name string, exclusive bool) {
	t.Helper()
	b, _ := json.Marshal(lockFile{Time: time.Now().Add(-2 * time.Hour), Exclusive: exclusive, Hostname: "a"})
	if err := mem.Save(context.Background(), name, b); err != nil {
		t.Fatal(err)
	}
}

// A prune that stood still must notice that a backup started meanwhile, and
// the other way round a backup removes only the lock of a prune.
func TestBackupRemovesTheLockOfAPausedPrune(t *testing.T) {
	old := lockLook
	lockLook = time.Millisecond
	defer func() { lockLook = old }()
	ctx := context.Background()
	mem := newMemBackend()
	p, err := Init(ctx, mem)
	if err != nil {
		t.Fatal(err)
	}
	lp, err := p.Lock(ctx, true, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lp.Unlock()
	stale(t, mem, lp.name, true)
	stale(t, mem, "locks/00000000000000aa", false)
	b, err := Open(ctx, mem)
	if err != nil {
		t.Fatal(err)
	}
	lb, err := b.Lock(ctx, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lb.Unlock()
	if err := p.lockHeld(ctx); !errors.Is(err, ErrLockLost) {
		t.Errorf("the prune goes on: %v", err)
	}
	if _, err := mem.Size(ctx, "locks/00000000000000aa"); err != nil {
		t.Errorf("the lock of another backup: %v", err)
	}
}

// A holder that woke up in the moment its lock was removed writes it again. On
// a storage that does not tell when a file was written it looks stale still:
// nothing may be deleted then.
func TestStaleHolderIsBack(t *testing.T) {
	old := lockLook
	lockLook = time.Millisecond
	defer func() { lockLook = old }()
	ctx := context.Background()
	mem := newMemBackend()
	a, l, _ := pausedWriter(t, ctx, mem)
	_ = a
	defer l.Unlock()
	b, err := Open(ctx, mem)
	if err != nil {
		t.Fatal(err)
	}
	lb, err := b.Lock(ctx, true, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lb.Unlock()
	stale(t, mem, l.name, false)
	packs := len(mem.objects("data/"))
	if _, err := b.Prune(ctx, PruneOptions{}); !errors.Is(err, ErrLockLost) {
		t.Errorf("prune beside a holder that is back: %v", err)
	}
	if n := len(mem.objects("data/")); n != packs || n == 0 {
		t.Errorf("%d of %d packs left", n, packs)
	}
}

// keepsLocks is a storage that deletes no lock but the client's own.
type keepsLocks struct {
	*memBackend
	name string
}

func (b *keepsLocks) Remove(ctx context.Context, name string) error {
	if name == b.name {
		return errors.New("permission denied")
	}
	return b.memBackend.Remove(ctx, name)
}

func TestStaleLockThatCannotBeRemoved(t *testing.T) {
	ctx := context.Background()
	be := &keepsLocks{newMemBackend(), "locks/00000000000000aa"}
	r, err := Init(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	stale(t, be.memBackend, be.name, true)
	l, err := r.Lock(ctx, false, 0)
	if err != nil {
		t.Fatalf("a backup is stopped by it: %v", err)
	}
	if err := r.lockHeld(ctx); err != nil {
		t.Errorf("and counts as lost: %v", err)
	}
	_ = l.Unlock()
	if _, err := r.Lock(ctx, true, 0); err == nil {
		t.Error("a prune goes on beside it")
	}
	if n := len(be.objects("locks/")); n != 1 {
		t.Errorf("%d locks left", n)
	}
}

// The lock goes while a prune writes its new index: the index must not stay,
// its packs may be deleted. Without encryption the other client may have
// written the same file: that one stays while its packs are there.
func TestPruneLosesItsLockWhileWriting(t *testing.T) {
	old := lockLook
	lockLook = time.Millisecond
	defer func() { lockLook = old }()
	ctx := context.Background()
	for _, pass := range []string{"", "secret"} {
		be := &sleepOnSave{memBackend: newMemBackend(), prefix: "index/"}
		r, err := Init(ctx, be, Password(pass))
		if err != nil {
			t.Fatal(err)
		}
		for i := range 2 { // two index files, which the prune makes one
			tr, err := r.SaveTree(ctx, &Tree{Nodes: []Node{{Name: string(rune('a' + i)), Type: NodeFile}}})
			if err != nil {
				t.Fatal(err)
			}
			if err := r.Flush(ctx); err != nil {
				t.Fatal(err)
			}
			if i == 0 { // the other one is garbage
				if _, err := r.SaveSnapshot(ctx, &Snapshot{Tree: tr, Time: time.Now()}); err != nil {
					t.Fatal(err)
				}
			}
		}
		before := len(be.objects("index/"))
		l, err := r.Lock(ctx, true, 0)
		if err != nil {
			t.Fatal(err)
		}
		be.lock = l.name
		if _, err := r.Prune(ctx, PruneOptions{}); !errors.Is(err, ErrLockLost) {
			t.Errorf("prune: %v", err)
		}
		if n := len(be.objects("index/")); n != before {
			t.Errorf("password %q: %d index files, before %d", pass, n, before)
		}
		if n := len(be.objects("data/")); n != 2 {
			t.Errorf("%d packs left", n)
		}
		_ = l.Unlock()
	}
}

// Without encryption an index file a backup wrote may be the one another client
// wrote too: it stays while its packs are there and nobody prunes.
func TestPlainIndexOfALostLock(t *testing.T) {
	old := lockLook
	lockLook = time.Millisecond
	defer func() { lockLook = old }()
	ctx := context.Background()
	for _, c := range []struct {
		what   string
		prune  bool // another client prunes now
		noPack bool
		stays  int
	}{{"packs there", false, false, 1}, {"a prune runs", true, false, 0}, {"pack gone", false, true, 0}} {
		be := &sleepOnSave{memBackend: newMemBackend(), prefix: "index/"}
		r, err := Init(ctx, be)
		if err != nil {
			t.Fatal(err)
		}
		l, err := r.Lock(ctx, false, 0)
		if err != nil {
			t.Fatal(err)
		}
		be.lock = l.name
		if _, err := r.SaveTree(ctx, &Tree{}); err != nil {
			t.Fatal(err)
		}
		r.mu.Lock()
		err = errors.Join(r.flushPackLocked(ctx), r.waitUploadsLocked())
		r.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		if c.prune {
			b, _ := json.Marshal(lockFile{Time: time.Now(), Exclusive: true, Hostname: "b"})
			if err := be.memBackend.Save(ctx, "locks/00000000000000bb", b); err != nil {
				t.Fatal(err)
			}
		}
		if c.noPack {
			for n := range be.objects("data/") {
				if err := be.Remove(ctx, n); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := r.Flush(ctx); !errors.Is(err, ErrLockLost) {
			t.Errorf("%s: %v", c.what, err)
		}
		if n := len(be.objects("index/")); n != c.stays {
			t.Errorf("%s: %d index files, want %d", c.what, n, c.stays)
		}
		_ = l.Unlock()
	}
}

// slowLocks is a storage that answers nothing about locks of others for long.
type slowLocks struct {
	*memBackend
	slow  bool
	lists int
}

func (b *slowLocks) List(ctx context.Context, dir string) ([]string, error) {
	if b.slow && dir == "locks" {
		b.lists++
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return b.memBackend.List(ctx, dir)
}

// Looking for the locks it removed takes one request and leaves the time to
// write the own one.
func TestPassedLocksDoNotStopTheRefresh(t *testing.T) {
	old := passedLook
	passedLook = 50 * time.Millisecond
	defer func() { passedLook = old }()
	ctx := context.Background()
	be := &slowLocks{memBackend: newMemBackend()}
	r, err := Init(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"aa", "ab", "ac"} {
		stale(t, be.memBackend, "locks/00000000000000"+n, false)
	}
	l, err := r.Lock(ctx, true, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Unlock()
	be.slow = true
	before := l.lastOK
	time.Sleep(5 * time.Millisecond)
	l.refreshOnce()
	if !l.lastOK.After(before) || be.lists != 1 || l.lost != nil {
		t.Errorf("refreshed %v, %d listings, %v", l.lastOK.After(before), be.lists, l.lost)
	}
	be.slow = false
	stale(t, be.memBackend, "locks/00000000000000ab", false)
	if err := r.lockHeld(ctx); !errors.Is(err, ErrLockLost) {
		t.Errorf("one is back: %v", err)
	}
}
