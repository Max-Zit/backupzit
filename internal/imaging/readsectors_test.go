package imaging

import (
	"io"
	"strings"
	"testing"
)

// badDisk is a reader whose bytes are 0xAB, with regions that cannot be read.
type badDisk struct {
	size   int64
	broken [][2]int64 // [from, to) in bytes
}

func (d badDisk) ReadAt(p []byte, off int64) (int, error) {
	end := off + int64(len(p))
	if off < 0 || end > d.size {
		return 0, io.EOF
	}
	for _, b := range d.broken {
		if off >= b[0] && off < b[1] {
			return 0, io.ErrUnexpectedEOF
		}
		if off < b[0] && end > b[0] {
			// Part of the request is fine, the rest is not: a short read.
			n := int(b[0] - off)
			for i := 0; i < n; i++ {
				p[i] = 0xAB
			}
			return n, nil
		}
	}
	for i := range p {
		p[i] = 0xAB
	}
	return len(p), nil
}

func TestAHealthyBlockIsReadWhole(t *testing.T) {
	buf := make([]byte, 8192)
	var unreadable int64
	if err := readTolerant(badDisk{size: 1 << 20}, buf, 0, &unreadable); err != nil {
		t.Fatal(err)
	}
	if unreadable != 0 {
		t.Fatalf("unreadable = %d", unreadable)
	}
	for i, b := range buf {
		if b != 0xAB {
			t.Fatalf("byte %d = %#x", i, b)
		}
	}
}

// A bad sector no longer fails the whole block: it is zeroed, the rest of the
// block is intact and the bytes are counted so the report can name them.
func TestABadSectorIsZeroedAndTheRestIsKept(t *testing.T) {
	buf := make([]byte, 8192)
	var unreadable int64
	disk := badDisk{size: 1 << 20, broken: [][2]int64{{4096, 8192}}}
	if err := readTolerant(disk, buf, 0, &unreadable); err != nil {
		t.Fatal(err)
	}
	if unreadable != 4096 {
		t.Fatalf("unreadable = %d, want 4096", unreadable)
	}
	for i := 0; i < 4096; i++ {
		if buf[i] != 0xAB {
			t.Fatalf("byte %d in the good sector = %#x", i, buf[i])
		}
	}
	for i := 4096; i < 8192; i++ {
		if buf[i] != 0 {
			t.Fatalf("byte %d in the bad sector = %#x, want 0", i, buf[i])
		}
	}
}

// Half a sector readable: the half that was read stays, the other half is zero.
func TestAPartlyReadSectorKeepsWhatWasRead(t *testing.T) {
	buf := make([]byte, 4096)
	var unreadable int64
	disk := badDisk{size: 1 << 20, broken: [][2]int64{{2048, 4096}}}
	if err := readTolerant(disk, buf, 0, &unreadable); err != nil {
		t.Fatal(err)
	}
	if unreadable != 2048 {
		t.Fatalf("unreadable = %d, want 2048", unreadable)
	}
	for i := 0; i < 2048; i++ {
		if buf[i] != 0xAB {
			t.Fatalf("byte %d = %#x", i, buf[i])
		}
	}
	for i := 2048; i < 4096; i++ {
		if buf[i] != 0 {
			t.Fatalf("byte %d = %#x, want 0", i, buf[i])
		}
	}
}

// Too much damage: the copy stops instead of spending hours on a dying disk.
func TestTooManyBadSectorsStopTheCopy(t *testing.T) {
	buf := make([]byte, 1<<20)
	var unreadable int64
	disk := badDisk{size: 256 << 20, broken: [][2]int64{{0, 256 << 20}}}
	var err error
	for off := int64(0); off < disk.size; off += int64(len(buf)) {
		if err = readTolerant(disk, buf, off, &unreadable); err != nil {
			break
		}
	}
	if err == nil {
		t.Fatalf("no error after %d MiB unreadable", unreadable>>20)
	}
	if !strings.Contains(err.Error(), "unreadable, the copy stops") {
		t.Fatalf("error = %v", err)
	}
	if unreadable <= UnreadableLimit {
		t.Fatalf("stopped at %d bytes, limit is %d", unreadable, UnreadableLimit)
	}
}

func TestUnreadableErrorNamesTheSize(t *testing.T) {
	if s := unreadableError(512).Error(); !strings.Contains(s, "512 bytes") {
		t.Fatalf("%s", s)
	}
	if s := unreadableError(8 << 10).Error(); !strings.Contains(s, "8 KiB") {
		t.Fatalf("%s", s)
	}
	if s := unreadableError(3 << 20).Error(); !strings.Contains(s, "3.0 MiB") {
		t.Fatalf("%s", s)
	}
}
