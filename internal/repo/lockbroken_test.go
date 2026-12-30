package repo

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// deletesFirst is storage that cannot replace a file: the old one is deleted
// and then, breaks times, the connection is cut before the new one is there.
type deletesFirst struct {
	*memBackend
	breaks int
	hook   func()
}

func (b *deletesFirst) Save(ctx context.Context, name string, data []byte) error {
	if strings.HasPrefix(name, "locks/") && b.breaks > 0 {
		b.breaks--
		_ = b.Remove(ctx, name)
		if b.hook != nil {
			b.hook()
		}
		return errors.New("connection lost")
	}
	return b.memBackend.Save(ctx, name, data)
}

// A refresh that deletes the lock file and then fails writes it again: the
// lock is lost only when somebody else locked the repository meanwhile.
func TestLockBrokenByItsOwnRefresh(t *testing.T) {
	oldLook, oldWait := lockLook, lockRetryWait
	lockLook, lockRetryWait = time.Millisecond, time.Millisecond
	defer func() { lockLook, lockRetryWait = oldLook, oldWait }()
	ctx := context.Background()
	be := &deletesFirst{memBackend: newMemBackend()}
	r, err := Init(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	l, err := r.Lock(ctx, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Unlock()
	be.breaks = 2
	l.refreshOnce()
	if err := r.lockHeld(ctx); err != nil || len(be.objects("locks/")) != 1 {
		t.Fatalf("after a broken refresh: %v, %d lock files", err, len(be.objects("locks/")))
	}
	other, err := Open(ctx, be.memBackend)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	be.breaks = 1
	var x *Lock
	be.hook = func() {
		if x, err = other.Lock(ctx, true, 0); err != nil {
			t.Error(err)
		}
	}
	l.refreshOnce()
	if !errors.Is(l.Err(), ErrLockLost) {
		t.Errorf("another client locked the repository meanwhile: %v", l.Err())
	}
	if n := be.objects("locks/"); len(n) != 1 || n[x.name] == nil {
		t.Errorf("lock files %d, want only the other client's", len(n))
	}
	_ = x.Unlock()
}
