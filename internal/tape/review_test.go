package tape

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// labelFor writes session 1 of set on t (a tape of another set now).
func labelFor(t *testing.T, tp *FakeTape, set string) *Label {
	t.Helper()
	ctx := context.Background()
	d := NewFakeDrive(tp)
	w, err := NewTapeWriter(ctx, cfg(set, 1), d, tp.Barcode, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	lb, _, err := ReadLabel(d)
	if err != nil {
		t.Fatal(err)
	}
	return lb
}

// noPosDrive is a drive whose driver does not know the file and block
// numbers.
type noPosDrive struct{ *FakeDrive }

func (d noPosDrive) Status() (Status, error) {
	st, err := d.FakeDrive.Status()
	st.File, st.Block = -1, -1
	return st, err
}

// Review M3: a session cut off without its filemark (the agent stopped)
// is ended before the next session appends, which starts in a file of its
// own; a tape that ends before what the set's state knows is refused.
func TestAppendAfterCrash(t *testing.T) {
	ctx := context.Background()
	for _, noPos := range []bool{false, true} {
		set := NewUUID()
		tp := NewFakeTape("BZ0001L7", 32<<20, 0)
		fd := NewFakeDrive(tp)
		var d Drive = fd
		if noPos {
			d = noPosDrive{fd}
		}
		objs := map[string][]byte{}
		var entries []CatalogEntry
		w, err := NewTapeWriter(ctx, cfg(set, 1), d, tp.Barcode, 1)
		if err != nil {
			t.Fatal(err)
		}
		objs[objName(1)] = randBytes(t, 300<<10)
		if err := w.WriteObject(ctx, objName(1), objs[objName(1)]); err != nil {
			t.Fatal(err)
		}
		cat, tapes, err := w.Finish(ctx)
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, cat.Entries...)
		next := tapes[0].NextFile
		lb, _, err := ReadLabel(d)
		if err != nil {
			t.Fatal(err)
		}
		// Session 2 is cut off: no trailer, no filemark.
		c2 := cfg(set, 2)
		c2.NextFile = next
		w2, err := AppendWriter(ctx, c2, d, lb)
		if err != nil {
			t.Fatal(err)
		}
		if err := w2.WriteObject(ctx, objName(2), randBytes(t, 200<<10)); err != nil {
			t.Fatal(err)
		}
		// Session 3 appends after it.
		c3 := cfg(set, 3)
		c3.NextFile = next
		w3, err := AppendWriter(ctx, c3, d, lb)
		if err != nil {
			t.Fatalf("no position %v: append after the cut-off session: %v", noPos, err)
		}
		objs[objName(3)] = randBytes(t, 300<<10)
		if err := w3.WriteObject(ctx, objName(3), objs[objName(3)]); err != nil {
			t.Fatal(err)
		}
		cat3, tapes3, err := w3.Finish(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if cat3.Entries[0].File != next+1 {
			t.Fatalf("no position %v: session 3 starts in file %d block %d, want file %d", noPos, cat3.Entries[0].File, cat3.Entries[0].Block, next+1)
		}
		entries = append(entries, cat3.Entries...)
		for _, n := range []int{1, 3} {
			if got := readObject(t, map[int]*FakeTape{1: tp}, entries, objName(n)); string(got) != string(objs[objName(n)]) {
				t.Fatalf("no position %v: object of session %d not read back", noPos, n)
			}
		}
		// The set's state knows more files than the tape has.
		c4 := cfg(set, 4)
		c4.NextFile = tapes3[0].NextFile + 5
		if _, err := AppendWriter(ctx, c4, d, lb); err == nil {
			t.Fatalf("no position %v: appended to a tape shorter than the set's state", noPos)
		}
	}
}

// Review L1: the mirrors of recycled sets of the drive's target are removed
// (not those of another drive, of older agents, or newer than the newest
// set the console keeps), and so are restore staging folders left behind.
func TestPruneMirrorsAndStaging(t *testing.T) {
	root := t.TempDir()
	base := time.Now().UTC().Add(-48 * time.Hour)
	mk := func(drive string, age int) string {
		s := &SetState{SetID: NewUUID(), Pool: "weekly", BlockSize: testBS, Created: base.Add(time.Duration(age) * time.Hour), Drive: drive}
		if err := s.Save(root); err != nil {
			t.Fatal(err)
		}
		return s.SetID
	}
	recycled := mk("/dev/nst0", 0)
	live := mk("/dev/nst0", 1)
	otherDrive := mk("/dev/nst1", 0)
	oldAgent := mk("", 0)
	newer := mk("/dev/nst0", 2) // not known to the console (yet)
	removed, err := PruneMirrors(root, "/dev/nst0", []string{live, "../../etc"})
	if err != nil || len(removed) != 1 || removed[0] != recycled {
		t.Fatalf("removed %v (%v), want %s", removed, err, recycled)
	}
	for _, id := range []string{live, otherDrive, oldAgent, newer} {
		if _, err := LoadSetState(root, id); err != nil {
			t.Errorf("set %s removed: %v", id, err)
		}
	}
	old, _ := StagingDir(root, live, 5)
	fresh, _ := StagingDir(root, live, 6)
	for _, d := range []string{old, fresh} {
		if err := os.MkdirAll(filepath.Join(d, "data", "ab"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-30 * time.Hour)
	for _, p := range []string{filepath.Join(old, "data", "ab"), filepath.Join(old, "data"), old} {
		if err := os.Chtimes(p, past, past); err != nil {
			t.Fatal(err)
		}
	}
	if got := PruneStaging(root, 24*time.Hour, time.Now()); len(got) != 1 || got[0] != old {
		t.Fatalf("staging removed: %v", got)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatal("a fresh staging folder was removed")
	}
}

func readLabelOf(t *testing.T, tp *FakeTape) *Label {
	t.Helper()
	lb, _, err := ReadLabel(NewFakeDrive(tp))
	if err != nil {
		t.Fatalf("label of %s: %v", tp.Barcode, err)
	}
	return lb
}

// Review H2: a recyclable tape (its old label listed by UUID, its barcode
// too as an older console sent it) becomes tape 1 of a new set; when the
// session spans, that tape is never taken again as tape 2 and relabelled.
func TestRecycledTapeNotTakenAgainWhenSpanning(t *testing.T) {
	ctx := context.Background()
	for _, withBlank := range []bool{true, false} {
		for _, known := range []bool{true, false} {
			old := NewUUID()
			x := NewFakeTape("BZ0001L7", 1<<20, 128<<10)
			oldLabel := labelFor(t, x, old)
			var slots []*FakeTape
			y := NewFakeTape("BZ0002L7", 1<<20, 128<<10)
			slots = append(slots, x)
			if withBlank {
				slots = append(slots, y)
			}
			d := NewFakeDrive(nil)
			ch := NewFakeChanger(append(slots, nil), d)
			set := NewUUID()
			lib := &Library{Drive: d, Changer: ch, Pool: "weekly", SetID: set,
				Recyclable: []string{"uuid:" + oldLabel.UUID, "BZ0001L7", "barcode:BZ0001L7"}}
			if known {
				lib.Known = map[string]KnownTape{}
			}
			bc, err := lib.LoadBlank(ctx)
			if err != nil || bc != "BZ0001L7" {
				t.Fatalf("first tape: %q %v", bc, err)
			}
			c := cfg(set, 1)
			c.NextTape = lib.NextTape
			w, err := NewTapeWriter(ctx, c, d, bc, 1)
			if err != nil {
				t.Fatal(err)
			}
			var werr error
			for i := range 2 {
				if werr = w.WriteObject(ctx, objName(i), randBytes(t, 600<<10)); werr != nil {
					break
				}
			}
			if werr == nil {
				_, _, werr = w.Finish(ctx)
			}
			if lb := readLabelOf(t, x); lb.SetID != set || lb.Seq != 1 {
				t.Fatalf("blank %v known %v: the recycled tape was relabelled as %d of %s (err %v)", withBlank, known, lb.Seq, lb.SetID, werr)
			}
			if withBlank {
				if werr != nil {
					t.Fatalf("spanning to the blank tape: %v", werr)
				}
				if lb := readLabelOf(t, y); lb.SetID != set || lb.Seq != 2 {
					t.Fatalf("second tape: %+v", lb)
				}
				if ch.Slots[0] != x {
					t.Error("the full tape did not go back to its slot")
				}
			} else if werr == nil {
				t.Fatal("spanning without a second tape succeeded")
			}
		}
	}
}
