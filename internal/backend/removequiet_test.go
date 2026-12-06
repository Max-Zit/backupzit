package backend

import (
	"context"
	"errors"
	"testing"
)

type removeProbe struct {
	Backend
	removed []string
	missing bool
}

func (p *removeProbe) Remove(_ context.Context, name string) error {
	p.removed = append(p.removed, name)
	if p.missing {
		return ErrNotFound
	}
	return nil
}

type quietProbe struct {
	removeProbe
	quiet []string
}

func (q *quietProbe) RemoveQuiet(_ context.Context, name string) error {
	q.quiet = append(q.quiet, name)
	return nil
}

func TestRemoveQuietFallsBackToRemove(t *testing.T) {
	p := &removeProbe{missing: true}
	if err := RemoveQuiet(context.Background(), p, "data/aa/x"); err != nil {
		t.Fatalf("a missing object is no error: %v", err)
	}
	if len(p.removed) != 1 {
		t.Errorf("removed %v", p.removed)
	}
	p2 := &removeProbe{}
	if err := RemoveQuiet(context.Background(), p2, "x"); err != nil {
		t.Fatal(err)
	}
}

func TestRemoveQuietUsesTheQuietRemoverBehindAThrottle(t *testing.T) {
	q := &quietProbe{}
	be := Throttle(q)
	if err := RemoveQuiet(context.Background(), be, "data/aa/x"); err != nil {
		t.Fatal(err)
	}
	if len(q.quiet) != 1 || len(q.removed) != 0 {
		t.Errorf("quiet %v, removed %v", q.quiet, q.removed)
	}
}

func TestRemoveQuietPassesOtherErrors(t *testing.T) {
	boom := errors.New("denied")
	p := &failingRemove{err: boom}
	if err := RemoveQuiet(context.Background(), p, "x"); !errors.Is(err, boom) {
		t.Fatalf("error %v", err)
	}
}

type failingRemove struct {
	Backend
	err error
}

func (f *failingRemove) Remove(context.Context, string) error { return f.err }
