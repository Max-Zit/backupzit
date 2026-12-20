package vmware

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"io"
	"math/rand"
	"testing"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/diskimg"
	"github.com/max-zit/backupzit/internal/repo"
)

// readStream decodes a streamOptimized VMDK strictly front to back, the
// way an import reads it: every marker, grain, grain table, the directory,
// the footer and the end-of-stream marker, and checks that the tables and
// the directory point to what was read.
func readStream(t *testing.T, b []byte) []byte {
	t.Helper()
	sec := func(i uint64) []byte { return b[i*512 : (i+1)*512] }
	h := sec(0)
	if binary.LittleEndian.Uint32(h) != 0x564d444b || binary.LittleEndian.Uint32(h[4:]) != 3 {
		t.Fatal("bad magic or version")
	}
	if fl := binary.LittleEndian.Uint32(h[8:]); fl&streamFlagComp == 0 || fl&streamFlagMarkers == 0 {
		t.Fatalf("flags %#x", fl)
	}
	capacity := binary.LittleEndian.Uint64(h[12:])
	descSectors := binary.LittleEndian.Uint64(h[36:])
	if binary.LittleEndian.Uint64(h[56:]) != streamGDAtEnd {
		t.Fatal("the header must leave the directory to the footer")
	}
	if !bytes.Contains(b[512:512*(1+descSectors)], []byte(`createType="streamOptimized"`)) {
		t.Fatal("no descriptor")
	}
	out := make([]byte, capacity*512)
	grainAt := map[uint64]uint64{} // grain → sector of its marker
	var tables [][]uint32
	tableAt := map[uint64]int{} // sector of a table → index
	pos := 1 + descSectors
	var gd []uint32
	for {
		m := sec(pos)
		size := binary.LittleEndian.Uint32(m[8:])
		if size > 0 { // a grain
			lba := binary.LittleEndian.Uint64(m)
			zr, err := zlib.NewReader(bytes.NewReader(b[pos*512+12 : pos*512+12+uint64(size)]))
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(zr)
			if err != nil || len(data) != sparseGrainBytes {
				t.Fatalf("grain at %d: %d bytes, %v", lba, len(data), err)
			}
			copy(out[lba*512:min(uint64(len(out)), lba*512+sparseGrainBytes)], data)
			grainAt[lba/sparseGrainSectors] = pos
			pos += (12 + uint64(size) + 511) / 512
			continue
		}
		n := binary.LittleEndian.Uint64(m)
		kind := binary.LittleEndian.Uint32(m[12:])
		pos++
		switch kind {
		case 0:
			if pos != uint64(len(b))/512 {
				t.Fatalf("end-of-stream at sector %d of %d", pos, len(b)/512)
			}
			// Every grain read must be in its table, and every table in the
			// directory.
			if len(gd) != len(tables) {
				t.Fatalf("%d tables, directory has %d", len(tables), len(gd))
			}
			for i, at := range gd {
				if tableAt[uint64(at)] != i {
					t.Fatalf("directory entry %d points to sector %d", i, at)
				}
			}
			for g, at := range grainAt {
				if got := tables[g/sparseGTEs][g%sparseGTEs]; uint64(got) != at {
					t.Fatalf("grain %d at sector %d, table says %d", g, at, got)
				}
			}
			return out
		case streamMarkerGT:
			tableAt[pos] = len(tables)
			gt := make([]uint32, sparseGTEs)
			for i := range gt {
				gt[i] = binary.LittleEndian.Uint32(b[pos*512+uint64(i)*4:])
			}
			tables = append(tables, gt)
		case streamMarkerGD:
			for i := uint64(0); i < (capacity+sparseGrainSectors*sparseGTEs-1)/(sparseGrainSectors*sparseGTEs); i++ {
				gd = append(gd, binary.LittleEndian.Uint32(b[pos*512+i*4:]))
			}
			if gdOff := binary.LittleEndian.Uint64(b[(pos+n+1)*512+56:]); gdOff != pos {
				t.Fatalf("footer directory %d, directory at %d", gdOff, pos)
			}
		case streamMarkerFooter:
		default:
			t.Fatalf("marker %d at sector %d", kind, pos-1)
		}
		pos += n
	}
}

func TestStreamVMDK(t *testing.T) {
	ctx := context.Background()
	be, err := backend.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	// 70 MiB + 12 KiB: crosses grain tables (32 MiB each) and ends in a
	// short block; one whole grain table (32–64 MiB) apart from a little
	// data at its start, and the blocks in between, stay empty.
	size := 70<<20 + 12<<10
	disk := make([]byte, size)
	rnd := rand.New(rand.NewSource(9))
	for _, off := range []int{0, 5 << 20, 33<<20 + 4096, 69 << 20, size - 1000} {
		rnd.Read(disk[off:min(off+300<<10, size)])
	}
	img, err := diskimg.Store(ctx, r, bytes.NewReader(disk), uint64(size), 0, "test", "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	ids, grains, err := sparseImage(ctx, r, &img)
	if err != nil {
		t.Fatal(err)
	}
	l, err := newStreamLayout(img.Size, grains, "lsilogic")
	if err != nil {
		t.Fatal(err)
	}
	var done uint64
	var b bytes.Buffer
	if err := l.writeStream(&b, imageGrains(ctx, r, &img.Partitions[0], ids, func(n uint64) { done += n })); err != nil {
		t.Fatal(err)
	}
	if int64(b.Len()) != l.Size() {
		t.Fatalf("size %d, layout says %d", b.Len(), l.Size())
	}
	if done != uint64(size) {
		t.Errorf("progress %d of %d", done, size)
	}
	if b.Len() > 20<<20 {
		t.Errorf("stream of %d bytes: empty blocks were stored", b.Len())
	}
	got := readStream(t, b.Bytes())
	if !bytes.Equal(got[:size], disk) {
		t.Fatal("disk read back from the stream differs")
	}
	// An empty disk is metadata only.
	el, err := newStreamLayout(1<<30, nil, "ide")
	if err != nil {
		t.Fatal(err)
	}
	b.Reset()
	if err := el.writeStream(&b, func(func(uint64, []byte) error) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if int64(b.Len()) != el.Size() || !bytes.Equal(readStream(t, b.Bytes()), make([]byte, 1<<30)) {
		t.Fatal("empty disk")
	}
}

func TestStreamRejectsUnknownGrains(t *testing.T) {
	l, err := newStreamLayout(1<<20, []uint64{0}, "lsilogic")
	if err != nil {
		t.Fatal(err)
	}
	err = l.writeStream(io.Discard, func(yield func(uint64, []byte) error) error {
		return yield(1, make([]byte, sparseGrainBytes))
	})
	if err == nil {
		t.Fatal("a grain outside the block map was written")
	}
	err = l.writeStream(io.Discard, func(func(uint64, []byte) error) error { return nil })
	if err == nil {
		t.Fatal("a missing grain went unnoticed")
	}
}

func TestStreamLayoutLimits(t *testing.T) {
	for _, tc := range []struct {
		name   string
		size   uint64
		grains []uint64
		ok     bool
	}{
		{"small", 70 << 20, []uint64{0, 1, 1119}, true},
		{"62 TB capacity, little data", 62_000_000_000_000, []uint64{0, 5}, true},
		{"over 64 TiB", 64<<40 + 1, nil, false},
		{"grain beyond the size", 1 << 20, []uint64{0, 16}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, err := newStreamLayout(tc.size, tc.grains, "lsilogic")
			if (err == nil) != tc.ok {
				t.Fatalf("layout %v, err %v", l != nil, err)
			}
		})
	}
}

func TestImportOVF(t *testing.T) {
	scsi := importOVF("bzrestore-x", 1234, 1<<30, "lsilogic")
	ide := importOVF("bzrestore-x", 1234, 1<<30, "ide")
	for _, want := range []string{`ovf:size="1234"`, `ovf:capacity="1073741824"`, "<Name>bzrestore-x</Name>", "streamOptimized", "lsilogic"} {
		if !bytes.Contains([]byte(scsi), []byte(want)) {
			t.Errorf("OVF lacks %s", want)
		}
	}
	if bytes.Contains([]byte(ide), []byte("lsilogic")) || !bytes.Contains([]byte(ide), []byte("<rasd:ResourceType>5</rasd:ResourceType>")) {
		t.Error("an IDE disk needs an IDE controller")
	}
}
