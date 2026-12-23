package repo

import (
	"context"
	"errors"
	"testing"
	"time"
)

var errNet = errors.New("connection reset by peer")

// flakyTrees fails the first reads of a part of a pack (fail counts them
// down).
type flakyTrees struct {
	*memBackend
	pack string
	fail int // failing reads left; -1: all
}

func (f *flakyTrees) LoadRange(ctx context.Context, name string, off int64, n int) ([]byte, error) {
	f.mu.Lock()
	hit := name == f.pack && f.fail != 0
	if hit && f.fail > 0 {
		f.fail--
	}
	f.mu.Unlock()
	if hit {
		return nil, errNet
	}
	return f.memBackend.LoadRange(ctx, name, off, n)
}

// L6: a folder listing the storage does not hand over now is not a damaged
// one. The recovery fails and keeps the notes, so that it can be repeated;
// a short error is tried again; a pack that is gone or cut short is damage,
// and the rest is recovered as before.
func TestRecoverListingNotReadableNow(t *testing.T) {
	ctx := context.Background()
	open := func(fail int) (*interruptedRepo, *flakyTrees, *Repository) {
		t.Helper()
		ir := buildInterrupted(t)
		loc, ok := openTest(t, ir.be).idx.Lookup(BlobHandle{Type: TreeBlob, ID: ir.ts})
		if !ok {
			t.Fatal("no listing S")
		}
		be := &flakyTrees{memBackend: ir.be, pack: packName(loc.Pack), fail: fail}
		r, err := Open(ctx, be, Password("pw"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = r.Close() })
		writeNote(t, r, 42, time.Time{}, NotedFolder{Comps: []string{"C", "S"}, Tree: ir.ts})
		return ir, be, r
	}

	_, be, r := open(-1)
	if res, err := r.RecoverPartial(ctx, RecoverOptions{Verify: true}); !errors.Is(err, errNet) {
		t.Fatalf("recovery with an unreachable listing: %+v, %v", res, err)
	}
	be.fail = 0
	if len(notes(t, r)) != 1 {
		t.Fatal("the note is gone")
	}
	if res, err := r.RecoverPartial(ctx, RecoverOptions{Verify: true}); err != nil || res.UnreadableTrees != 0 || len(res.Roots) != 2 {
		t.Fatalf("second try: %+v, %v", res, err)
	}

	// A short error.
	ir, _, r := open(3)
	res, err := r.RecoverPartial(ctx, RecoverOptions{Verify: true})
	if err != nil || res.UnreadableTrees != 0 || rootOf(res, ir.t1) == nil {
		t.Fatalf("after a short error: %+v, %v", res, err)
	}

	// Gone for good.
	_, be, r = open(0)
	_ = be.Remove(ctx, be.pack)
	if res, err := r.RecoverPartial(ctx, RecoverOptions{Verify: true}); err != nil || res.UnreadableTrees == 0 {
		t.Fatalf("with the pack gone: %+v, %v", res, err)
	}
	_, be, r = open(0)
	be.objs[be.pack] = be.objs[be.pack][:10]
	if res, err := r.RecoverPartial(ctx, RecoverOptions{Verify: true}); err != nil || res.UnreadableTrees == 0 {
		t.Fatalf("with the pack cut short: %+v, %v", res, err)
	}
}
