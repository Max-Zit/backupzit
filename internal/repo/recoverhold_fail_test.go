package repo

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
)

// flakyNotesBackend fails reads that fail(op, name) picks with a storage
// error (not "not found").
type flakyNotesBackend struct {
	backend.Backend
	fail func(op, name string) bool
}

var errStorageDown = errors.New("connection reset by peer")

func (b *flakyNotesBackend) List(ctx context.Context, dir string) ([]string, error) {
	if b.fail("list", dir) {
		return nil, errStorageDown
	}
	return b.Backend.List(ctx, dir)
}

func (b *flakyNotesBackend) Load(ctx context.Context, name string) ([]byte, error) {
	if b.fail("load", name) {
		return nil, errStorageDown
	}
	return b.Backend.Load(ctx, name)
}

func (b *flakyNotesBackend) LoadRange(ctx context.Context, name string, off int64, n int) ([]byte, error) {
	if b.fail("range", name) {
		return nil, errStorageDown
	}
	return b.Backend.LoadRange(ctx, name, off, n)
}

// 0.75 review S4: what the recover notes keep is read fail closed. A note,
// the pack list, a pack header or a folder listing the storage cannot hand
// over just then makes prune fail (nothing is deleted); only a damaged
// pack (PC) or a missing file is skipped (TestPruneKeepsRecoverable).
func TestPruneFailsClosedOnRecoverNoteReadErrors(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name string
		fail func(ir *interruptedRepo) func(op, name string) bool
	}{
		{"note", func(*interruptedRepo) func(string, string) bool {
			return func(op, name string) bool { return op == "load" && strings.HasPrefix(name, recoverNoteDir+"/") }
		}},
		{"pack list", func(*interruptedRepo) func(string, string) bool {
			// The pack lists prune reads before the notes work; the one
			// for what the notes name fails.
			notesRead := false
			return func(op, name string) bool {
				if op == "load" && strings.HasPrefix(name, recoverNoteDir+"/") {
					notesRead = true
				}
				return notesRead && op == "list" && name == "data"
			}
		}},
		{"pack header", func(ir *interruptedRepo) func(string, string) bool {
			return func(op, name string) bool { return op == "range" && name == ir.pb }
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			ir := buildInterrupted(t)
			r := openTest(t, ir.be)
			writeNote(t, r, 42, time.Time{}, NotedFolder{Comps: []string{"C", "Data", "Projects"}, Tree: ir.t1}, NotedFolder{Comps: []string{"C", "Mail"}, Tree: ir.t2})
			before := ir.be.objects("")
			fb := &flakyNotesBackend{Backend: ir.be, fail: c.fail(ir)}
			fr, err := Open(ctx, fb, Password("pw"))
			if err != nil {
				t.Fatal(err)
			}
			defer fr.Close()
			if _, err := fr.Prune(ctx, PruneOptions{}); err == nil || !strings.Contains(err.Error(), "recover note") || !errors.Is(err, errStorageDown) {
				t.Fatalf("prune went on although what a note names could not be read: %v", err)
			}
			for n := range before {
				if strings.HasPrefix(n, "locks/") {
					continue
				}
				if _, ok := ir.be.objs[n]; !ok {
					t.Errorf("%s was deleted", n)
				}
			}
		})
	}
}
