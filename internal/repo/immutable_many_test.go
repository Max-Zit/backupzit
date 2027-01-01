package repo

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
)

// manyVersionsStore is storage with Object Lock where somebody uploaded the
// configuration thousands of times.
type manyVersionsStore struct {
	*memBackend
	order []string
	again error
}

func (b *manyVersionsStore) LockDays() int { return 30 }
func (b *manyVersionsStore) KeepLocked(_ context.Context, names []string) (int, error) {
	if slices.Equal(names, []string{"config"}) {
		b.order = append(b.order, "config")
		return 1, b.again
	}
	var many *backend.ErrManyVersions
	n := 0
	for _, name := range names {
		if name == "config" {
			many = &backend.ErrManyVersions{Names: []string{name}}
			continue
		}
		b.order = append(b.order, name)
		n++
	}
	if many != nil {
		return n, many
	}
	return n, nil
}

func TestKeepImmutableLeavesManyVersionsForLast(t *testing.T) {
	ctx := context.Background()
	be := &manyVersionsStore{memBackend: newMemBackend()}
	r, err := Init(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := r.SaveTree(ctx, &Tree{})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	sn := &Snapshot{Tree: tr, Time: time.Now()}
	if _, err := r.SaveSnapshot(ctx, sn); err != nil {
		t.Fatal(err)
	}
	n, err := r.KeepImmutable(ctx, sn)
	if err != nil || n != len(be.order) || be.order[n-1] != "config" || !slices.ContainsFunc(be.order, func(s string) bool { return strings.HasPrefix(s, "data/") }) {
		t.Errorf("%d %v %v", n, be.order, err)
	}
	be.again = errors.New("replaced")
	if _, err := r.KeepImmutable(ctx, sn); err == nil || err.Error() != "replaced" {
		t.Errorf("what the second look found: %v", err)
	}
}
