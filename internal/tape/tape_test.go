package tape

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
)

const testBS = MinBlockSize

var testKey = []byte("0123456789abcdef0123456789abcdef")

func objName(i int) string {
	h := sha256Hex([]byte(fmt.Sprint(i)))
	return "data/" + h[:2] + "/" + h
}

func randBytes(t *testing.T, n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func cfg(set string, session int) WriterConfig {
	return WriterConfig{BlockSize: testBS, Pool: "weekly", SetID: set, Key: testKey, Session: session, Full: session == 1}
}

// readObject assembles an object from its catalog entries on the tapes.
func readObject(t *testing.T, tapes map[int]*FakeTape, entries []CatalogEntry, name string) []byte {
	t.Helper()
	var out []byte
	for _, e := range entries {
		if e.Name != name {
			continue
		}
		d := NewFakeDrive(tapes[e.Seq])
		l, block, err := ReadLabel(d)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := VerifyLabel(block, testKey); err != nil {
			t.Fatal(err)
		}
		r := NewReader(d, l)
		if int64(len(out)) != e.Offset {
			t.Fatalf("part of %s at %d, have %d", name, e.Offset, len(out))
		}
		if err := r.ReadPart(context.Background(), e, func(p []byte) error { out = append(out, p...); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func TestLabelRoundTripAndForeign(t *testing.T) {
	set := NewUUID()
	l := &Label{Format: FormatVersion, UUID: NewUUID(), Barcode: "BZ0001L7", Pool: "weekly", SetID: set, Seq: 1, BlockSize: testBS}
	key := LabelKey("secret", set)
	b, err := EncodeLabel(l, key)
	if err != nil {
		t.Fatal(err)
	}
	got, err := VerifyLabel(b, key)
	if err != nil || got.UUID != l.UUID || got.Seq != 1 {
		t.Fatalf("verify: %v %+v", err, got)
	}
	if _, err := VerifyLabel(b, LabelKey("other", set)); !errors.Is(err, ErrLabelMAC) {
		t.Fatalf("other key: %v", err)
	}
	// An altered label (another sequence number) does not verify.
	alt := bytes.Replace(b, []byte(`"seq":1`), []byte(`"seq":2`), 1)
	if _, err := VerifyLabel(alt, key); !errors.Is(err, ErrLabelMAC) {
		t.Fatalf("altered: %v", err)
	}
	if _, err := DecodeLabel(make([]byte, testBS)); !errors.Is(err, ErrNotLabel) {
		t.Fatalf("foreign: %v", err)
	}
	// A label without a set verifies without a key.
	ub, err := EncodeLabel(&Label{Format: FormatVersion, UUID: NewUUID(), Pool: "weekly", BlockSize: testBS}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyLabel(ub, nil); err != nil {
		t.Fatal(err)
	}
}

func TestObjectNames(t *testing.T) {
	h := sha256Hex(nil)
	for name, ok := range map[string]bool{
		"config": true, "keys/" + h: true, "index/" + h: true, "snapshots/" + h: true,
		"data/" + h[:2] + "/" + h: true, "recover/note-1.json": true,
		"data/" + h: false, "data/zz/" + h: false, "../config": false, "keys/../config": false,
		"locks/" + h: false, "/config": false, "index/" + h + "/x": false, "recover/..": false,
		"recover/a\\b": false, "": false,
	} {
		if ValidObjectName(name) != ok {
			t.Errorf("%q: want %v", name, ok)
		}
	}
}

func TestWriterFullAndIncremental(t *testing.T) {
	ctx := context.Background()
	set := NewUUID()
	tp := NewFakeTape("BZ0001L7", 64<<20, 1<<20)
	d := NewFakeDrive(tp)
	w, err := NewTapeWriter(ctx, cfg(set, 1), d, tp.Barcode, 1)
	if err != nil {
		t.Fatal(err)
	}
	objs := map[string][]byte{}
	for i := range 5 {
		objs[objName(i)] = randBytes(t, i*50000+1)
		if err := w.WriteObject(ctx, objName(i), objs[objName(i)]); err != nil {
			t.Fatal(err)
		}
	}
	empty := "index/" + sha256Hex([]byte("e"))
	objs[empty] = nil
	if err := w.WriteObject(ctx, empty, nil); err != nil {
		t.Fatal(err)
	}
	cat1, tapes, err := w.Finish(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(tapes) != 1 || tapes[0].NextFile != 2 || len(cat1.Entries) != 6 {
		t.Fatalf("tapes %+v entries %d", tapes, len(cat1.Entries))
	}
	// Session 2 appends to the same tape.
	l, block, err := ReadLabel(d)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyLabel(block, testKey); err != nil {
		t.Fatal(err)
	}
	w2, err := AppendWriter(ctx, cfg(set, 2), d, l)
	if err != nil {
		t.Fatal(err)
	}
	objs[objName(10)] = randBytes(t, 300000)
	if err := w2.WriteObject(ctx, objName(10), objs[objName(10)]); err != nil {
		t.Fatal(err)
	}
	cat2, _, err := w2.Finish(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if cat2.Entries[0].File != 2 {
		t.Fatalf("session 2 in file %d", cat2.Entries[0].File)
	}
	all := append(append([]CatalogEntry{}, cat1.Entries...), cat2.Entries...)
	for name, want := range objs {
		if got := readObject(t, map[int]*FakeTape{1: tp}, all, name); !bytes.Equal(got, want) {
			t.Fatalf("%s: read %d bytes, want %d", name, len(got), len(want))
		}
	}
	// The catalog survives JSON and validation.
	b, _ := json.Marshal(cat2)
	back, err := DecodeCatalog(b)
	if err != nil || len(back.Entries) != 1 || back.Entries[0] != cat2.Entries[0] {
		t.Fatalf("catalog round trip: %v", err)
	}
	// Scanning session 1 finds every record and the trailer's catalog.
	r := NewReader(d, l)
	var objects int
	var trailer *Catalog
	err = r.ScanFile(ctx, 1, func(h *RecordHeader) bool { return h.Kind == KindTrailer }, func(rec *ScannedRecord) error {
		switch rec.Header.Kind {
		case KindObject:
			objects++
		case KindTrailer:
			trailer, err = DecodeCatalog(rec.Payload)
			return err
		}
		return nil
	})
	if err != nil || objects != 6 || trailer == nil || len(trailer.Entries) != 6 {
		t.Fatalf("scan: %v objects %d trailer %v", err, objects, trailer != nil)
	}
}

func TestWriterSpansTapes(t *testing.T) {
	ctx := context.Background()
	set := NewUUID()
	tapes := map[int]*FakeTape{}
	mk := func(i int) *FakeTape { return NewFakeTape(fmt.Sprintf("BZ%04dL5", i), 1<<20, 128<<10) }
	tapes[1] = mk(1)
	d := NewFakeDrive(tapes[1])
	c := cfg(set, 1)
	c.NextTape = func(ctx context.Context, seq int) (Drive, string, error) {
		_ = d.Unload()
		tapes[seq] = mk(seq)
		d.Insert(tapes[seq])
		return d, tapes[seq].Barcode, nil
	}
	w, err := NewTapeWriter(ctx, c, d, tapes[1].Barcode, 1)
	if err != nil {
		t.Fatal(err)
	}
	objs := map[string][]byte{}
	for i := range 4 {
		objs[objName(i)] = randBytes(t, 600<<10)
		if err := w.WriteObject(ctx, objName(i), objs[objName(i)]); err != nil {
			t.Fatal(err)
		}
	}
	cat, used, err := w.Finish(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(used) < 3 || !used[0].Full {
		t.Fatalf("tapes used: %+v", used)
	}
	spanned := 0
	for _, e := range cat.Entries {
		if e.Offset > 0 {
			spanned++
		}
	}
	if spanned == 0 {
		t.Fatal("no object spans two tapes")
	}
	for name, want := range objs {
		if got := readObject(t, tapes, cat.Entries, name); !bytes.Equal(got, want) {
			t.Fatalf("%s: read %d bytes, want %d", name, len(got), len(want))
		}
	}
	// The second tape starts with a continuation session header.
	d2 := NewFakeDrive(tapes[2])
	l, _, err := ReadLabel(d2)
	if err != nil || l.Seq != 2 || l.SetID != set {
		t.Fatalf("label 2: %v %+v", err, l)
	}
	r := NewReader(d2, l)
	first := true
	err = r.ScanFile(ctx, 1, nil, func(rec *ScannedRecord) error {
		if first {
			first = false
			if rec.Header.Kind != KindSession || rec.Header.Session.Continues == nil || rec.Header.Session.Continues.Seq != 1 {
				return fmt.Errorf("no continuation header: %+v", rec.Header)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A drive without an early warning: the block that does not fit goes to
// the next tape.
func TestWriterSpansAtEndOfMedium(t *testing.T) {
	ctx := context.Background()
	set := NewUUID()
	tapes := map[int]*FakeTape{1: NewFakeTape("", 700<<10, 0)}
	d := NewFakeDrive(tapes[1])
	c := cfg(set, 1)
	c.NextTape = func(ctx context.Context, seq int) (Drive, string, error) {
		tapes[seq] = NewFakeTape("", 700<<10, 0)
		d.Remove()
		d.Insert(tapes[seq])
		return d, "", nil
	}
	w, err := NewTapeWriter(ctx, c, d, "", 1)
	if err != nil {
		t.Fatal(err)
	}
	obj := randBytes(t, 1500<<10)
	if err := w.WriteObject(ctx, objName(1), obj); err != nil {
		t.Fatal(err)
	}
	cat, used, err := w.Finish(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(used) < 3 {
		t.Fatalf("tapes: %+v", used)
	}
	if got := readObject(t, tapes, cat.Entries, objName(1)); !bytes.Equal(got, obj) {
		t.Fatal("object spanned at the end of medium differs")
	}
}

func TestReaderDetectsCorruption(t *testing.T) {
	ctx := context.Background()
	set := NewUUID()
	tp := NewFakeTape("", 64<<20, 0)
	d := NewFakeDrive(tp)
	w, err := NewTapeWriter(ctx, cfg(set, 1), d, "", 1)
	if err != nil {
		t.Fatal(err)
	}
	data := randBytes(t, 5*testBS)
	if err := w.WriteObject(ctx, objName(1), data); err != nil {
		t.Fatal(err)
	}
	cat, _, err := w.Finish(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Block 0 is the label, 1 the session header, 2 the record's first.
	if err := tp.CorruptBlock(4, 1000); err != nil {
		t.Fatal(err)
	}
	l, _, _ := ReadLabel(d)
	r := NewReader(d, l)
	err = r.ReadPart(ctx, cat.Entries[0], func([]byte) error { return nil })
	if err == nil || !bytes.Contains([]byte(err.Error()), []byte("checksum mismatch")) {
		t.Fatalf("corruption not found: %v", err)
	}
	// A catalog entry pointing at another record is refused.
	e := cat.Entries[0]
	e.Block = 1
	if err := r.ReadPart(ctx, e, func([]byte) error { return nil }); err == nil {
		t.Fatal("wrong position accepted")
	}
}

func TestLibraryChangerBlankAndTape(t *testing.T) {
	ctx := context.Background()
	set := NewUUID()
	used := NewFakeTape("BZ0001L7", 32<<20, 0)
	blank := NewFakeTape("BZ0002L7", 32<<20, 0)
	clean := NewFakeTape("CLN001L1", 32<<20, 0)
	d := NewFakeDrive(nil)
	ch := NewFakeChanger([]*FakeTape{used, clean, blank, nil}, d)
	known := map[string]KnownTape{}
	lib := &Library{Drive: d, Changer: ch, Pool: "weekly", Known: known}
	// Tape 1 of the set on BZ0001L7.
	d.Insert(used)
	ch.Slots[0] = nil
	ch.source[0] = fakeSlotBase
	w, err := NewTapeWriter(ctx, cfg(set, 1), d, used.Barcode, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	bc, err := lib.LoadBlank(ctx)
	if err != nil || bc != "BZ0002L7" {
		t.Fatalf("blank: %q %v", bc, err)
	}
	if known["BZ0001L7"].SetID != set || !known["BZ0002L7"].Blank {
		t.Fatalf("known: %+v", known)
	}
	if ch.Slots[0] != used {
		t.Fatal("the used tape did not go back to its slot")
	}
	lb, err := lib.LoadTape(ctx, Want{SetID: set, Seq: 1, Barcode: "BZ0001L7"}, testKey)
	if err != nil || lb.Seq != 1 {
		t.Fatalf("load tape: %v", err)
	}
	media, slots, loaded, err := lib.Scan()
	if err != nil || slots != 4 || !loaded || len(media) != 3 {
		t.Fatalf("scan: %v %d %v %+v", err, slots, loaded, media)
	}
	// No blank left: the library waits; the wait gives up.
	lib.Recyclable = nil
	ch.Slots[2] = nil
	lib.Known = map[string]KnownTape{"BZ0001L7": {SetID: set, UUID: lb.UUID}}
	waited := 0
	lib.Wait = func(ctx context.Context, w Want) error {
		waited++
		if w.Reason != WantBlank {
			t.Fatalf("want %+v", w)
		}
		if waited == 1 {
			ch.Slots[3] = NewFakeTape("BZ0009L7", 32<<20, 0) // the operator puts one in
			return nil
		}
		return errors.New("cancelled")
	}
	bc, err = lib.LoadBlank(ctx)
	if err != nil || bc != "BZ0009L7" || waited != 1 {
		t.Fatalf("after wait: %q %v %d", bc, err, waited)
	}
	// A recyclable tape of the set may be used again.
	lib.Recyclable = []string{"BZ0001L7"} // a labelled tape: never by its barcode alone (review H2)
	ch.Slots[3] = nil
	_ = d.Unload()
	_, _ = ch.take(fakeDriveBase)
	if bc, err := lib.LoadBlank(ctx); err == nil {
		t.Fatalf("a labelled tape recycled by its barcode: %q", bc)
	}
	lib.Recyclable = []string{"uuid:" + lb.UUID}
	if err := lib.UnloadDrive(); err != nil {
		t.Fatal(err)
	}
	bc, err = lib.LoadBlank(ctx)
	if err != nil || bc != "BZ0001L7" {
		t.Fatalf("recyclable: %q %v", bc, err)
	}
}

func TestLibraryStandaloneWaits(t *testing.T) {
	ctx := context.Background()
	set := NewUUID()
	t1 := NewFakeTape("", 32<<20, 0)
	d := NewFakeDrive(t1)
	w, err := NewTapeWriter(ctx, cfg(set, 1), d, "", 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	var wants []Want
	lib := &Library{Drive: d, Pool: "weekly", Wait: func(ctx context.Context, w Want) error {
		wants = append(wants, w)
		switch len(wants) {
		case 1:
			d.Remove()
			d.Insert(NewFakeTape("", 32<<20, 0))
		case 2:
			d.Remove()
			d.Insert(t1)
		}
		return nil
	}}
	if _, err := lib.LoadBlank(ctx); err != nil || len(wants) != 1 || wants[0].Reason != WantBlank {
		t.Fatalf("blank: %v %+v", err, wants)
	}
	lb, err := lib.LoadTape(ctx, Want{SetID: set, Seq: 1}, testKey)
	if err != nil || lb.Seq != 1 || len(wants) != 2 || wants[1].Reason != WantTape {
		t.Fatalf("tape: %v %+v", err, wants)
	}
}

func TestLabelBlank(t *testing.T) {
	d := NewFakeDrive(NewFakeTape("", 32<<20, 0))
	l, err := LabelBlank(d, "weekly", "BZ0003L7", 0, false)
	if err != nil || l.SetID != "" {
		t.Fatal(err)
	}
	ctx := context.Background()
	set := NewUUID()
	w, err := NewTapeWriter(ctx, WriterConfig{Pool: "weekly", SetID: set, Key: testKey, Session: 1}, d, "BZ0003L7", 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := LabelBlank(d, "weekly", "BZ0003L7", 0, false); err == nil {
		t.Fatal("a tape of a set was labelled again without force")
	}
	if _, err := LabelBlank(d, "weekly", "BZ0003L7", 0, true); err != nil {
		t.Fatal(err)
	}
}

func TestParseElementStatus(t *testing.T) {
	// One page of two storage elements with volume tags, one drive page
	// with a device identifier.
	desc := func(addr int, full bool, tag string, ident string) []byte {
		d := make([]byte, 12+36+4+len(ident))
		d[0], d[1] = byte(addr>>8), byte(addr)
		if full {
			d[2] = 1
		}
		copy(d[12:44], fmt.Sprintf("%-32s", tag))
		if ident != "" {
			d[48+3] = byte(len(ident))
			copy(d[52:], ident)
		}
		return d
	}
	page := func(t byte, descs ...[]byte) []byte {
		l := len(descs[0])
		var body []byte
		for _, d := range descs {
			body = append(body, d...)
		}
		h := []byte{t, 0x80, byte(l >> 8), byte(l), 0, byte(len(body) >> 16), byte(len(body) >> 8), byte(len(body))}
		return append(h, body...)
	}
	p1 := page(2, desc(1000, true, "BZ0001L7", ""), desc(1001, false, "", ""))
	p2 := page(4, desc(500, true, "BZ0002L7", "IBM ULT3580 BZDRV11"))
	body := append(p1, p2...)
	b := append([]byte{0, 0, 0, 3, 0, byte(len(body) >> 16), byte(len(body) >> 8), byte(len(body))}, body...)
	els, err := parseElementStatus(b)
	if err != nil || len(els) != 3 {
		t.Fatalf("%v %+v", err, els)
	}
	if els[0].Barcode != "BZ0001L7" || !els[0].Full || els[1].Full || els[2].Type != ElemDrive || els[2].Ident != "IBM ULT3580 BZDRV11" {
		t.Fatalf("%+v", els)
	}
	inv := inventoryFrom(elementAssignment{}, els)
	if DriveIndexBySerial(inv, "BZDRV11") != 0 || DriveIndexBySerial(inv, "BZDRV12") != -1 {
		t.Fatal("serial mapping")
	}
	// Cut short anywhere: no panic, no garbage beyond what arrived.
	for i := range b {
		_, _ = parseElementStatus(b[:i])
	}
}

func TestSelfTest(t *testing.T) {
	d := NewFakeDrive(NewFakeTape("", 64<<20, 0))
	rep, err := SelfTest(context.Background(), d, SelfTestOptions{BlockSize: testBS, Objects: 3, ObjectSize: 300 << 10})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Records != 4 || rep.Written != 4*300<<10 {
		t.Fatalf("%+v", rep)
	}
	l, _, err := ReadLabel(d)
	if err != nil || l.SetID != "" || l.Pool != "" {
		t.Fatalf("label after the self test: %v %+v", err, l)
	}
}

func TestCDBs(t *testing.T) {
	if c := cdbReadElementStatus(ElemDrive, 0x1f4, 2, maxElementReply, true, true); !bytes.Equal(c, []byte{0xb8, 0x14, 0x01, 0xf4, 0, 2, 1, 0x10, 0, 0, 0, 0}) {
		t.Fatalf("read element status % x", c)
	}
	if c := cdbMoveMedium(1, 1000, 500); !bytes.Equal(c, []byte{0xa5, 0, 0, 1, 0x03, 0xe8, 0x01, 0xf4, 0, 0, 0, 0}) {
		t.Fatalf("move medium % x", c)
	}
	if c := cdbInquiry(0x80, true, 255); !bytes.Equal(c, []byte{0x12, 1, 0x80, 0, 255, 0}) {
		t.Fatalf("inquiry % x", c)
	}
	if c := cdbModeSenseEAA(255); c[0] != 0x1a || c[2] != 0x1d {
		t.Fatalf("mode sense % x", c)
	}
	ms := []byte{23, 0, 0, 0, 0x1d, 0x12, 0, 1, 0, 1, 0x03, 0xe8, 0, 10, 0, 10, 0, 1, 0x01, 0xf4, 0, 2}
	ea, err := parseModeSenseEAA(ms)
	if err != nil || ea.slot != 1000 || ea.slots != 10 || ea.drive != 500 || ea.drives != 2 {
		t.Fatalf("%v %+v", err, ea)
	}
}
