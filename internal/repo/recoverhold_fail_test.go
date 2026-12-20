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

// 0.75 cross-review: a folder listing a note names that the index knows,
// whose bytes the storage hands over but which do not decode, is
// corruption: prune stops (nothing deleted) and says what to do, instead
// of freeing what the listing held.
func TestPruneFailsClosedOnDamagedIndexedNoteTree(t *testing.T) {
	ctx := context.Background()
	ir := buildInterrupted(t)
	r := openTest(t, ir.be)
	writeNote(t, r, 42, time.Time{}, NotedFolder{Comps: []string{"C", "Data", "Projects"}, Tree: ir.t1})
	loc, ok := r.idx.Lookup(BlobHandle{Type: TreeBlob, ID: ir.t1})
	if !ok {
		t.Fatal("T1 is not in the index")
	}
	pn := packName(loc.Pack)
	pack := append([]byte(nil), ir.be.objs[pn]...)
	pack[loc.Offset+loc.Length/2] ^= 0xff
	ir.be.objs[pn] = pack
	before := ir.be.objects("")
	fr := openTest(t, ir.be)
	_, err := fr.Prune(ctx, PruneOptions{})
	if err == nil || !strings.Contains(err.Error(), "is damaged") || !strings.Contains(err.Error(), ir.t1.Short()) || !strings.Contains(err.Error(), "dismiss the recovery") {
		t.Fatalf("prune went on although a listing a note names is damaged: %v", err)
	}
	for n := range before {
		if strings.HasPrefix(n, "locks/") {
			continue
		}
		if _, ok := ir.be.objs[n]; !ok {
			t.Errorf("%s was deleted", n)
		}
	}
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
			} else if c.name == "note" && (!strings.Contains(err.Error(), "the recover note "+recoverNoteDir+"/") || !strings.Contains(err.Error(), "remove that file")) {
				// The administrator learns which file to remove when the
				// storage never hands it over.
				t.Errorf("prune error does not name the note: %v", err)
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

// 0.76 F4: a pack too short to hold a header (a cut-short upload) is
// damaged, not a storage problem: prune skips it while notes are live,
// says so, and goes on, instead of failing every night until the note
// expires. A storage error stays fail closed (above).
func TestPruneSkipsShortPackWhileNotesLive(t *testing.T) {
	ctx := context.Background()
	ir := buildInterrupted(t)
	r := openTest(t, ir.be)
	writeNote(t, r, 42, time.Time{}, NotedFolder{Comps: []string{"C", "Data", "Projects"}, Tree: ir.t1})
	short := Hash([]byte("cu"))
	ir.be.objs[packName(short)] = []byte("cu") // shorter than the 4-byte trailer
	fr := openTest(t, ir.be)
	var log []string
	if _, err := fr.Prune(ctx, PruneOptions{Progress: func(m string) { log = append(log, m) }}); err != nil {
		t.Fatalf("prune stopped on a pack too short to hold a header: %v", err)
	}
	if !strings.Contains(strings.Join(log, "\n"), "pack "+short.Short()+": only 2 bytes") {
		t.Errorf("the skipped pack is not logged: %q", log)
	}
}
