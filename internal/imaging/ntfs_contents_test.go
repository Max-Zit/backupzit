package imaging

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
)

func ntfsCluster(v int) []byte { return bytes.Repeat([]byte{byte(v)}, 4096) }

// ntfsNamed is the record of a file f in the root folder with these attributes.
func ntfsNamed(n int64, attrs ...[]byte) []byte {
	return ntfsRecord(n, 1, append([][]byte{ntfsInfo, ntfsResident(0x30, "", 3, ntfsFileName(rootRecord, 1, "f"))}, attrs...)...)
}

// wantFile reads \f and compares it.
func wantFile(t *testing.T, what string, d *ntfsDisk, want []byte) {
	t.Helper()
	r, size, err := openNTFSDisk(t, d).ReadFile(`\f`)
	if err != nil {
		t.Errorf("%s: %v", what, err)
		return
	}
	if b, err := io.ReadAll(r); err != nil || size != int64(len(want)) || !bytes.Equal(b, want) {
		t.Errorf("%s: read %d bytes, size %d, want %d: %v", what, len(b), size, len(want), err)
	}
}

func withF(record []byte) *ntfsDisk {
	d := newNTFSDisk(4096)
	d.parts[ntfsMFT*4096+100*1024] = record
	d.setRecord(rootRecord, 3, ntfsIndexRoot(ntfsEntry(100, rootRecord, "f")))
	return d
}

// A very fragmented file has its data in many attribute records. The chain ended
// after 21 of them, and at one of a single cluster.
func TestNTFSManyRecords(t *testing.T) {
	for _, x := range []struct{ parts, one int }{{2, -1}, {21, -1}, {22, -1}, {200, -1}, {4, 1}, {5, 4}} {
		d := newNTFSDisk(4096)
		var list, want []byte
		n := func(i int) int64 {
			if i == x.one {
				return 1
			}
			return 2
		}
		size := int64(0)
		for i := range x.parts {
			size += n(i) * 4096
		}
		vcn := int64(0)
		for i := range x.parts {
			lcn := int64(3<<20) + int64(i)*100
			for k := range n(i) {
				c := ntfsCluster(1 + i)
				d.parts[(lcn+k)*4096] = c
				want = append(want, c...)
			}
			rec, s := int64(1000+i), size
			if i > 0 {
				s = 0 // only the first part has the size
			}
			ext := ntfsRecord(rec, 1, ntfsNonResident(0x80, "", 7, vcn, n(i), s, ntfsRun(n(i), lcn)))
			nle.PutUint64(ext[32:], 100)
			d.parts[ntfsMFT*4096+rec*1024] = ext
			e := make([]byte, 32)
			nle.PutUint32(e, 0x80)
			nle.PutUint16(e[4:], 32)
			e[7] = 26
			nle.PutUint64(e[8:], uint64(vcn))
			nle.PutUint64(e[16:], uint64(rec))
			nle.PutUint16(e[24:], 7)
			list = append(list, e...)
			vcn += n(i)
		}
		d.parts[(5<<20)*4096] = list
		cl := int64(len(list)+4095) / 4096
		d.parts[ntfsMFT*4096+100*1024] = ntfsNamed(100, ntfsNonResident(0x20, "", 9, 0, cl, int64(len(list)), ntfsRun(cl, 5<<20)))
		d.setRecord(rootRecord, 3, ntfsIndexRoot(ntfsEntry(100, rootRecord, "f")))
		wantFile(t, fmt.Sprintf("%d records, of one cluster: %d", x.parts, x.one), d, want)
	}
}

// The units of a compressed file (16 clusters) in several pieces on the disk.
func TestNTFSCompressedFragments(t *testing.T) {
	hole := func(n byte) []byte { return []byte{0x01, n} }
	// One cluster that unpacks to 64 KiB of 'A'.
	var packed []byte
	for range 16 {
		packed = append(packed, 3, 0xB0, 2, 'A')
		packed = binary.LittleEndian.AppendUint16(packed, 4095-3)
	}
	const at = 3 << 20
	for _, x := range []struct {
		name string
		runs [][]byte
		want func(raw func(from, n int) []byte) []byte
	}{
		{"8+8, 32", [][]byte{ntfsRun(8, at), ntfsRun(8, 100), ntfsRun(32, 100)},
			func(raw func(int, int) []byte) []byte {
				return append(append(raw(0, 8), raw(100, 8)...), raw(200, 32)...)
			}},
		{"8+24, 16", [][]byte{ntfsRun(8, at), ntfsRun(24, 100), ntfsRun(16, 100)},
			func(raw func(int, int) []byte) []byte {
				return append(append(raw(0, 8), raw(100, 24)...), raw(200, 16)...)
			}},
		{"5+5+6, hole, 16", [][]byte{ntfsRun(5, at), ntfsRun(5, 100), ntfsRun(6, 100), hole(16), ntfsRun(16, 100)},
			func(raw func(int, int) []byte) []byte {
				return append(append(append(append(raw(0, 5), raw(100, 5)...), raw(200, 6)...), make([]byte, 65536)...), raw(300, 16)...)
			}},
		{"packed, hole of two units, 16", [][]byte{ntfsRun(1, at+500), hole(31), ntfsRun(16, -500)},
			func(raw func(int, int) []byte) []byte {
				return append(append(bytes.Repeat([]byte{'A'}, 65536), make([]byte, 65536)...), raw(0, 16)...)
			}},
		{"packed twice", [][]byte{ntfsRun(1, at+500), hole(15), ntfsRun(1, 1), hole(15)},
			func(func(int, int) []byte) []byte { return bytes.Repeat([]byte{'A'}, 2*65536) }},
	} {
		d := newNTFSDisk(4096)
		for i := range int64(400) {
			d.parts[(at+i)*4096] = ntfsCluster(int(i%250) + 1)
		}
		d.parts[(at+500)*4096], d.parts[(at+501)*4096] = packed, packed
		want := x.want(func(from, n int) (b []byte) {
			for i := from; i < from+n; i++ {
				b = append(b, ntfsCluster(i%250+1)...)
			}
			return b
		})
		data := ntfsNonResident(0x80, "", 4, 0, int64(len(want)/4096), int64(len(want)), x.runs...)
		nle.PutUint16(data[12:], 1)
		nle.PutUint16(data[34:], 4)
		d.parts[ntfsMFT*4096+100*1024] = ntfsNamed(100, data)
		d.setRecord(rootRecord, 3, ntfsIndexRoot(ntfsEntry(100, rootRecord, "f")))
		wantFile(t, x.name, d, want)
	}
}

// Files whose data does not hold their contents were restored as zeros or as
// ciphertext, of the right size and without a word.
func TestNTFSContentElsewhere(t *testing.T) {
	sparse := func(flags uint16) []byte {
		b := ntfsNonResident(0x80, "", 4, 0, 16, 65536, []byte{0x01, 16})
		nle.PutUint16(b[12:], flags)
		return b
	}
	tagged := func(tag uint32) []byte {
		b := make([]byte, 24)
		nle.PutUint32(b, tag)
		nle.PutUint16(b[4:], 16)
		return ntfsResident(0xC0, "", 5, b)
	}
	info := func(attrs uint32) []byte {
		b := make([]byte, 48)
		nle.PutUint32(b[32:], attrs)
		return ntfsResident(0x10, "", 0, b)
	}
	stream := ntfsResident(0x80, "s", 6, []byte("stream"))
	name := ntfsResident(0x30, "", 3, ntfsFileName(rootRecord, 1, "f"))
	for what, x := range map[string]struct {
		rec  []byte
		gone bool
	}{
		"deduplicated":    {ntfsRecord(100, 1, ntfsInfo, name, sparse(0x8000), stream, tagged(0x80000013)), true},
		"CompactOS":       {ntfsRecord(100, 1, ntfsInfo, name, sparse(0x8000), stream, tagged(0x80000017)), true},
		"EFS":             {ntfsRecord(100, 1, ntfsInfo, name, sparse(0x4000), stream), true},
		"OneDrive, cloud": {ntfsRecord(100, 1, info(0x400000), name, sparse(0x8000), stream, tagged(0x9000601A)), true},
		"OneDrive, local": {ntfsRecord(100, 1, info(0x20), name, sparse(0x8000), stream, tagged(0x9000601A)), false},
		"sparse":          {ntfsRecord(100, 1, ntfsInfo, name, sparse(0x8000), stream), false},
	} {
		v := openNTFSDisk(t, withF(x.rec))
		if _, _, err := v.ReadFile(`\f`); errors.Is(err, ErrContentElsewhere) != x.gone || !x.gone && err != nil {
			t.Errorf("%s: %v", what, err)
		}
		r, _, err := v.ReadFile(`\f:s`)
		if err != nil {
			t.Errorf("%s, stream: %v", what, err)
			continue
		}
		if b, _ := io.ReadAll(r); string(b) != "stream" {
			t.Errorf("%s, stream: %q", what, b)
		}
		st, err := v.Extract(t.Context(), []string{`\f`}, func(p string) string { return t.TempDir() + "/f" }, nil)
		if err != nil || (len(st.Errors) > 0) != x.gone {
			t.Errorf("%s, restore: %+v %v", what, st, err)
		}
	}
}

// An index block no longer in use may name a deleted file whose record another
// file has now: its contents must not come back under that name.
func TestNTFSStaleEntry(t *testing.T) {
	d := newNTFSDisk(4096)
	d.parts[ntfsMFT*4096+100*1024] = ntfsFile(100, "f")
	d.parts[ntfsMFT*4096+101*1024] = ntfsFile(101, "other")
	d.parts[(3<<20)*4096] = ntfsIndexBlock(ntfsEntry(101, rootRecord, "f"))
	d.parts[(3<<20+1)*4096] = ntfsIndexBlock(ntfsEntry(100, rootRecord, "f"), ntfsEntry(101, rootRecord, "other"))
	d.setRecord(rootRecord, 3, ntfsIndexRoot(), ntfsNonResident(0xA0, "$I30", 6, 0, 2, 8192, ntfsRun(2, 3<<20)))
	wantFile(t, "stale entry", d, []byte("f"))
	v := openNTFSDisk(t, d)
	if r, _, err := v.ReadFile(`\OTHER`); err != nil {
		t.Errorf("another case: %v", err)
	} else if b, _ := io.ReadAll(r); string(b) != "other" {
		t.Errorf("another case: %q", b)
	}
}

// Damage in an index block that is in use is an error, in another one it is not.
func TestNTFSIndexBitmap(t *testing.T) {
	bad := ntfsIndexBlock(ntfsEntry(102, rootRecord, "x"))
	nle.PutUint16(bad[24+40+8:], 3) // an entry smaller than a real one
	torn := ntfsIndexBlock(ntfsEntry(102, rootRecord, "x"))
	nle.PutUint16(torn[4:], 0x800)
	nle.PutUint16(torn[6:], 9)
	torn[0x800], torn[510] = 1, 7 // not the same mark at the end of the sector
	baad := ntfsIndexBlock(ntfsEntry(102, rootRecord, "x"))
	copy(baad, "BAAD")
	for what, block := range map[string][]byte{"entry": bad, "fixup": torn, "mark": baad} {
		for _, used := range []byte{1, 3} {
			d := newNTFSDisk(4096)
			d.parts[ntfsMFT*4096+100*1024] = ntfsFile(100, "f")
			d.parts[(3<<20)*4096] = ntfsIndexBlock(ntfsEntry(100, rootRecord, "f"))
			d.parts[(3<<20+1)*4096] = block
			d.setRecord(rootRecord, 3, ntfsIndexRoot(), ntfsNonResident(0xA0, "$I30", 6, 0, 2, 8192, ntfsRun(2, 3<<20)),
				ntfsResident(0xB0, "$I30", 7, []byte{used, 0, 0, 0, 0, 0, 0, 0}))
			l, err := openNTFSDisk(t, d).List(`\`)
			if (err != nil) != (used == 3) || err == nil && (len(l) != 1 || l[0].Name != "f") {
				t.Errorf("%s, used %d: %v %v", what, used, l, err)
			}
		}
	}
}

// A file that was deleted and made again: a freed index block still names its old
// record, which keeps the name but is not in use.
func TestNTFSDeletedRecord(t *testing.T) {
	d := newNTFSDisk(4096)
	d.parts[ntfsMFT*4096+100*1024] = ntfsFile(100, "f")
	old := ntfsNamed(101, ntfsResident(0x80, "", 4, []byte("DELETED")))
	nle.PutUint16(old[22:], 0)
	d.parts[ntfsMFT*4096+101*1024] = old
	d.parts[(3<<20)*4096] = ntfsIndexBlock(ntfsEntry(101, rootRecord, "f"))
	d.parts[(3<<20+1)*4096] = ntfsIndexBlock(ntfsEntry(100, rootRecord, "f"))
	d.setRecord(rootRecord, 3, ntfsIndexRoot(), ntfsNonResident(0xA0, "$I30", 6, 0, 2, 8192, ntfsRun(2, 3<<20)))
	wantFile(t, "deleted and made again", d, []byte("f"))
	if l, err := openNTFSDisk(t, d).List(`\`); err != nil || len(l) != 1 || l[0].ID != 100 {
		t.Errorf("%+v %v", l, err)
	}
}

// The storage cannot be read for a moment: no file may be missing without a
// word, and the next try works.
func TestNTFSReadErrorIsNoMissingFile(t *testing.T) {
	d := newNTFSDisk(4096)
	d.parts[ntfsMFT*4096+100*1024] = ntfsFile(100, "f")
	const far = 5000 // in another part of the $MFT than f
	d.parts[ntfsMFT*4096+far*1024] = ntfsFile(far, "g")
	d.setRecord(rootRecord, 3, ntfsIndexRoot(ntfsEntry(100, rootRecord, "f"), ntfsEntry(far, rootRecord, "g")))
	v := openNTFSDisk(t, d)
	d.fail = func(off int64, n int) error {
		if at := int64(ntfsMFT*4096 + far*1024); off <= at && at < off+int64(n) {
			return errors.New("no connection")
		}
		return nil
	}
	if l, err := v.List(`\`); err == nil || !strings.Contains(err.Error(), "no connection") {
		t.Errorf("list: %v %v", l, err)
	}
	if _, _, err := v.ReadFile(`\g`); err == nil {
		t.Error("open without an error")
	}
	d.fail = nil
	if l, err := v.List(`\`); err != nil || len(l) != 2 {
		t.Errorf("the next try: %v %v", l, err)
	}
}
