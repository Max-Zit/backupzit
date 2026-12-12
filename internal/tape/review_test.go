package tape

import (
	"context"
	"testing"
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
