package tape

import (
	"encoding/json"
	"strings"
	"testing"
)

// Everything read from a tape or a device is untrusted: the parsers must
// never panic, and what they accept must pass the same checks a writer's
// output does.

func FuzzDecodeRecordHead(f *testing.F) {
	h := sha256Hex(nil)
	for _, rh := range []RecordHeader{
		{Kind: KindObject, Name: "data/" + h[:2] + "/" + h, Size: 10, SHA256: h, Offset: 3},
		{Kind: KindTrailer, Size: 5, SHA256: h},
		{Kind: KindSession, Session: &SessionHeader{SetID: NewUUID(), Session: 1, Seq: 1, Continues: &Continuation{Seq: 1, Name: "config"}}},
	} {
		b, err := encodeRecordHead(&rh)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b)
	}
	f.Add([]byte(recordMagic + "\x00\x00\x00\x05{\"k\":"))
	f.Fuzz(func(t *testing.T, b []byte) {
		h, n, err := DecodeRecordHead(b)
		if err != nil {
			return
		}
		if n > len(b) || n < frameHead {
			t.Fatalf("header length %d of %d", n, len(b))
		}
		if h.Kind == KindObject && (!ValidObjectName(h.Name) || strings.Contains(h.Name, "..")) {
			t.Fatalf("bad name accepted: %q", h.Name)
		}
		if h.Size < 0 || h.Size > MaxObjectSize || h.Offset < 0 || h.Offset > h.Size {
			t.Fatalf("bad size accepted: %+v", h)
		}
	})
}

func FuzzDecodeLabel(f *testing.F) {
	b, err := EncodeLabel(&Label{Format: FormatVersion, UUID: NewUUID(), SetID: NewUUID(), Seq: 1, Pool: "p", BlockSize: MinBlockSize}, testKey)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(b[:400], MinBlockSize)
	f.Add([]byte(labelMagic+"\x00\x00\x10\x00"), 0)
	f.Fuzz(func(t *testing.T, head []byte, size int) {
		if size < 0 || size > MaxBlockSize {
			return
		}
		block := make([]byte, max(size, len(head)))
		copy(block, head)
		l, err := VerifyLabel(block, testKey)
		if err == nil && (l.validate() != nil || l.BlockSize != len(block)) {
			t.Fatalf("bad label accepted: %+v", l)
		}
		if l2, err := DecodeLabel(block); err == nil && l2.validate() != nil {
			t.Fatalf("bad label decoded: %+v", l2)
		}
	})
}

func FuzzDecodeCatalog(f *testing.F) {
	h := sha256Hex(nil)
	c := Catalog{SetID: NewUUID(), Session: 1, Tapes: []TapeRef{{Seq: 1, UUID: NewUUID()}},
		Entries: []CatalogEntry{{Name: "config", Size: 3, SHA256: h, Length: 3, PartSHA256: h, Seq: 1, File: 1, Block: 2}}}
	b, _ := json.Marshal(c)
	f.Add(b)
	f.Fuzz(func(t *testing.T, b []byte) {
		c, err := DecodeCatalog(b)
		if err != nil {
			return
		}
		for _, e := range c.Entries {
			if e.Name != "" && !ValidObjectName(e.Name) || e.Offset+e.Length > e.Size || e.File < 1 {
				t.Fatalf("bad entry accepted: %+v", e)
			}
		}
	})
}

func FuzzParseElementStatus(f *testing.F) {
	f.Add([]byte{0, 0, 0, 1, 0, 0, 0, 20, 2, 0x80, 0, 12, 0, 0, 0, 12, 3, 0xe8, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0})
	f.Fuzz(func(t *testing.T, b []byte) {
		els, err := parseElementStatus(b)
		if err == nil && len(els) > maxElements*4 {
			t.Fatal("too many elements")
		}
		for _, e := range els {
			if !ValidBarcode(e.Barcode) {
				t.Fatalf("bad barcode %q", e.Barcode)
			}
		}
		_, _ = parseModeSenseEAA(b)
		_, _ = parseVPDSerial(b)
		_ = parseSense(b)
	})
}
