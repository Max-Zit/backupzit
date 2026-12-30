package repo

import (
	"context"
	"errors"
	"testing"
)

// A snapshot that is gone counts as removed, but not while the whole
// repository is away.
func TestRemoveSnapshotOrGone(t *testing.T) {
	ctx := context.Background()
	be := newMemBackend()
	r, err := Init(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	r.be = &strictRemove{be}
	id := Hash([]byte("gone"))
	if err := r.RemoveSnapshotOrGone(ctx, id, false); err != nil {
		t.Errorf("gone: %v", err)
	}
	if err := r.RemoveSnapshotOrGone(ctx, id, true); err == nil {
		t.Error("gone from immutable storage counts as removed")
	}
	be.mu.Lock()
	be.objs = map[string][]byte{}
	be.mu.Unlock()
	if err := r.RemoveSnapshotOrGone(ctx, id, false); !errors.Is(err, errNoRepository) {
		t.Errorf("with the storage away: %v", err)
	}
}

// strictRemove answers like a disk: a file that is not there is an error.
type strictRemove struct{ *memBackend }

func (b *strictRemove) Remove(ctx context.Context, name string) error {
	if _, err := b.Size(ctx, name); err != nil {
		return err
	}
	return b.memBackend.Remove(ctx, name)
}
