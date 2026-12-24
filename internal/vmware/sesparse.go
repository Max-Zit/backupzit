package vmware

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sort"
	"sync"
)

// The temporary copy of a disk is asked for as a flat thin disk, and an ESXi
// host makes one. vCenter (seen with 8.0.3) ignores the format when the
// source is a delta in the SEsparse format of VMFS 6, which is what the
// quiesced snapshot of a Windows VM holds, and makes the copy SEsparse too
// (#200). Such a copy is complete and has no parent; it is read here.
//
// All numbers are little-endian 64-bit words, positions and sizes count
// sectors of 512 bytes. The file starts with a header, a second one with the
// state follows. The disk is split into grains (4 KiB); a directory points to
// tables, a table entry to the grain's data.

const (
	seMagic      = 0xcafebabe
	seStateMagic = 0xcafecafe
	seVersion    = 0x0000000200000001 // 2.1
	seSector     = 512

	// The type of a table entry is in its highest four bits.
	seAbsent   = 0x0 // never written
	seUnmapped = 0x1 // given back by the guest
	seZero     = 0x2
	seData     = 0x3

	// The highest 32 bits of a directory entry in use.
	seDirUsed = 0x10000000

	// Limits of what is believed from the file.
	seMaxCapacity = 128 << 40 / seSector
	seMaxTables   = 64 // kept in memory
)

// seSparse reads a standalone SEsparse extent as the disk it holds.
type seSparse struct {
	r          io.ReaderAt
	size       int64 // of the disk, bytes
	grain      int64 // bytes
	perTable   int64 // entries of a table
	tables     int64 // position of the first table, bytes
	tableCount int64
	data       int64 // position of the first grain, bytes
	dataGrains int64
	dir        []uint64

	mu    sync.Mutex
	cache map[int64][]uint64
	order []int64
}

var errSESparse = errors.New("the copy of the disk (SEsparse format) cannot be read")

func readFull(r io.ReaderAt, b []byte, off int64) error {
	n, err := r.ReadAt(b, off)
	if n == len(b) {
		return nil
	}
	if err == nil || err == io.EOF {
		err = errors.New("the file ends too early")
	}
	return err
}

// openSESparse checks the headers and reads the directory; capacity is what
// the descriptor says, in sectors.
func openSESparse(r io.ReaderAt, capacity int64) (*seSparse, error) {
	bad := func(what string) error { return fmt.Errorf("%w: %s", errSESparse, what) }
	head := make([]byte, 2*seSector)
	if err := readFull(r, head, 0); err != nil {
		return nil, fmt.Errorf("%w: %v", errSESparse, err)
	}
	word := func(i int) uint64 { return binary.LittleEndian.Uint64(head[8*i:]) }
	switch {
	case word(0) != seMagic:
		return nil, bad("no header")
	case word(1) != seVersion:
		return nil, bad(fmt.Sprintf("unknown version %#x", word(1)))
	case word(2) != uint64(capacity) || capacity <= 0 || capacity > seMaxCapacity: // #nosec G115 -- checked positive
		return nil, bad("its size differs from the descriptor")
	case word(3) != 8 || word(4) != 64:
		return nil, bad("unknown grain or table size")
	case word(5) != 0:
		return nil, bad("unknown flags")
	case word(10) == 0 || word(10) > 1<<20:
		return nil, bad("no state header")
	}
	state := make([]byte, 32)
	if err := readFull(r, state, int64(word(10))*seSector); err != nil { // #nosec G115 -- bounded above
		return nil, fmt.Errorf("%w: %v", errSESparse, err)
	}
	if binary.LittleEndian.Uint64(state) != seStateMagic {
		return nil, bad("no state header")
	}
	if binary.LittleEndian.Uint64(state[24:]) != 0 {
		return nil, bad("changes in its journal are not applied yet")
	}
	// Positions and sizes of the directory, the tables and the grains.
	for _, i := range []int{16, 17, 18, 19, 24, 25} {
		if word(i) > 1<<40 {
			return nil, bad("a part of it lies outside the file")
		}
	}
	s := &seSparse{r: r, size: capacity * seSector, grain: 8 * seSector, perTable: 64 * seSector / 8,
		tables: int64(word(18)) * seSector, tableCount: int64(word(19)) / 64, // #nosec G115 -- bounded above
		data: int64(word(24)) * seSector, dataGrains: int64(word(25)) / 8, // #nosec G115 -- bounded above
		cache: map[int64][]uint64{}}
	n := (s.size + s.grain*s.perTable - 1) / (s.grain * s.perTable)
	if n*8 > int64(word(17))*seSector { // #nosec G115 -- bounded above
		return nil, bad("its directory is too small")
	}
	b := make([]byte, n*8)
	if err := readFull(r, b, int64(word(16))*seSector); err != nil { // #nosec G115 -- bounded above
		return nil, fmt.Errorf("%w: %v", errSESparse, err)
	}
	s.dir = make([]uint64, n)
	for i := range s.dir {
		s.dir[i] = binary.LittleEndian.Uint64(b[8*i:])
		if e := s.dir[i]; e != 0 && (e>>32 != seDirUsed || int64(e&0xffffffff) >= s.tableCount) {
			return nil, bad("unknown directory entry")
		}
	}
	return s, nil
}

// table returns the entries of table i of the disk, nil when nothing of its
// part was ever written.
func (s *seSparse) table(i int64) ([]uint64, error) {
	e := s.dir[i]
	if e == 0 {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if t, ok := s.cache[i]; ok {
		return t, nil
	}
	b := make([]byte, s.perTable*8)
	if err := readFull(s.r, b, s.tables+int64(e&0xffffffff)*int64(len(b))); err != nil {
		return nil, fmt.Errorf("%w: %w", errSESparse, err)
	}
	t := make([]uint64, s.perTable)
	for k := range t {
		t[k] = binary.LittleEndian.Uint64(b[8*k:])
	}
	if len(s.order) >= seMaxTables {
		delete(s.cache, s.order[0])
		s.order = s.order[1:]
	}
	s.cache[i], s.order = t, append(s.order, i)
	return t, nil
}

// seGap is how much unwanted data is read along to save a request, seRead the
// most that is asked for at once.
const (
	seGap  = 256 << 10
	seRead = 32 << 20
)

// ReadAt reads the disk. A part that cannot be understood is an error, never
// zeros.
func (s *seSparse) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("negative position")
	}
	if off >= s.size {
		return 0, io.EOF
	}
	short := int64(len(p)) > s.size-off
	if short {
		p = p[:s.size-off]
	}
	clear(p)
	// piece is a part of p and where its data is in the file.
	type piece struct{ at, file, n int64 }
	var ps []piece
	for at := int64(0); at < int64(len(p)); {
		g := (off + at) / s.grain
		in := (off + at) % s.grain
		n := min(s.grain-in, int64(len(p))-at)
		t, err := s.table(g / s.perTable)
		if err != nil {
			return 0, err
		}
		if t != nil {
			switch e := t[g%s.perTable]; e >> 60 {
			case seAbsent:
				if e != 0 {
					return 0, fmt.Errorf("%w: unknown table entry %#x", errSESparse, e)
				}
			case seUnmapped, seZero:
			case seData:
				// The number of the grain: its lowest 12 bits are bits 48 to
				// 59 of the entry, the others bits 0 to 47.
				k := int64(e>>48&0xfff | e&0xffffffffffff<<12) // #nosec G115 -- 60 bits
				if k >= s.dataGrains {
					return 0, fmt.Errorf("%w: a table entry points outside the file", errSESparse)
				}
				ps = append(ps, piece{at, s.data + k*s.grain + in, n})
			default:
				return 0, fmt.Errorf("%w: unknown table entry %#x", errSESparse, e)
			}
		}
		at += n
	}
	sort.Slice(ps, func(i, j int) bool { return ps[i].file < ps[j].file })
	for i := 0; i < len(ps); {
		j, end := i+1, ps[i].file+ps[i].n
		for j < len(ps) && ps[j].file-end <= seGap && ps[j].file+ps[j].n-ps[i].file <= seRead {
			end = max(end, ps[j].file+ps[j].n)
			j++
		}
		if j == i+1 {
			if err := readFull(s.r, p[ps[i].at:ps[i].at+ps[i].n], ps[i].file); err != nil {
				return 0, fmt.Errorf("%w: %w", errSESparse, err)
			}
		} else {
			b := make([]byte, end-ps[i].file)
			if err := readFull(s.r, b, ps[i].file); err != nil {
				return 0, fmt.Errorf("%w: %w", errSESparse, err)
			}
			for _, x := range ps[i:j] {
				copy(p[x.at:x.at+x.n], b[x.file-ps[i].file:])
			}
		}
		i = j
	}
	if short {
		return len(p), io.EOF
	}
	return len(p), nil
}

// openCopy opens the temporary copy of a disk: flat, or SEsparse when vCenter
// made it so.
func (c *Client) openCopy(ctx context.Context, disk dsPath) (io.ReaderAt, error) {
	x, err := c.diskExtent(ctx, disk)
	if err != nil {
		return nil, err
	}
	if x.kind != "SESPARSE" {
		flat, err := x.flat(disk)
		if err != nil {
			// Not the VM's disk but our own copy: nothing to consolidate.
			return nil, fmt.Errorf("the temporary copy %s has the format %q, which cannot be read", disk, x.createType)
		}
		return openFile(ctx, c, flat), nil
	}
	if x.child {
		return nil, fmt.Errorf("the temporary copy %s is not complete: it refers to another disk", disk)
	}
	return openSESparse(openFile(ctx, c, disk.join(x.file)), x.sectors)
}
