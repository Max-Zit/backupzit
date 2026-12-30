package repo

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// deletesFirst is storage whose failed write of a lock file leaves none.
type deletesFirst struct {
	*memBackend
	hook func()
}

func (b *deletesFirst) Save(ctx context.Context, name string, data []byte) error {
	if strings.HasPrefix(name, "locks/") && b.hook != nil {
		hook := b.hook
		b.hook = nil
		_ = b.Remove(ctx, name)
		hook()
		return errors.New("connection lost")
	}
	return b.memBackend.Save(ctx, name, data)
}

// A lock whose file was gone for a moment is lost, also when nobody holds the
// repository any more: another client may have locked it, pruned and unlocked it
// in between, and with that what this backup had stored is gone.
func TestLockGoneForAMoment(t *testing.T) {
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
	other, err := Open(ctx, be.memBackend)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	be.hook = func() {
		x, err := other.Lock(ctx, true, 0)
		if err != nil {
			t.Error(err)
			return
		}
		if _, err := other.Prune(ctx, PruneOptions{}); err != nil {
			t.Error(err)
		}
		_ = x.Unlock()
	}
	l.refreshOnce()
	if err := r.lockHeld(ctx); !errors.Is(err, ErrLockLost) {
		t.Errorf("another client pruned meanwhile: %v", err)
	}
}
