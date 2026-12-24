package tape

import (
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"sync"
)

// A folder on a fast disk can take the place of the memory the spool
// collects packs in (#124): a computer that produces 20 to 50 MiB/s fills a
// memory buffer only for a second or two of writing, so the drive still
// stops all the time; a few GiB keep it streaming for half a minute.
//
// The packs are appended to segment files that have no name: each is
// removed from its folder as soon as it is open, so nothing is left behind
// when the agent or the computer stops, and nobody can open them.

// segmentSize is when a segment file takes no further pack; its space is
// free again once all its packs are on tape.
var segmentSize int64 = 256 << 20

// bufferMargin is free space the buffer leaves in its folder.
var bufferMargin int64 = 1 << 30

// MaxBufferChunk is the largest chunk size of a buffer folder.
const MaxBufferChunk = 200 << 30

// checkBufferDir: only root may be able to redirect the folder (a variable for
// tests, whose folders are below /tmp).
var checkBufferDir = CheckMirrorRoot

var crcTable = crc32.MakeTable(crc32.Castagnoli)

type segment struct {
	f       *os.File
	path    string // "" once removed from its folder
	size    int64
	pending int  // packs not read back yet
	sealed  bool // takes no further pack
}

func (g *segment) close() {
	_ = g.f.Close()
	if g.path != "" {
		_ = os.Remove(g.path)
	}
}

// diskPack is where a pack waits.
type diskPack struct {
	seg  *segment
	off  int64
	size int
	crc  uint32
}

// diskBuffer keeps packs in a folder until they are written to tape. put
// is called by one goroutine at a time, get by another.
type diskBuffer struct {
	dir  string
	mu   sync.Mutex
	cur  *segment
	open map[*segment]bool
}

// openDiskBuffer checks the folder and returns the buffer and the chunk
// size that fits: chunk, or less when the folder has little free space.
func openDiskBuffer(dir string, chunk int64) (*diskBuffer, int64, error) {
	if err := checkBufferDir(dir); err != nil {
		return nil, 0, err
	}
	// Not created: a disk that is not mounted must not turn into gigabytes
	// on the system disk.
	fi, err := os.Stat(dir)
	if err != nil {
		return nil, 0, err
	}
	if !fi.IsDir() {
		return nil, 0, fmt.Errorf("%s is not a folder", dir)
	}
	chunk = min(chunk, MaxBufferChunk)
	if free, err := diskFree(dir); err == nil {
		// One chunk goes to tape while the next one is collected.
		fits := (int64(min(free, 1<<62)) - bufferMargin - segmentSize) / 2 // #nosec G115 -- limited to 2^62
		chunk = min(chunk, fits)
	}
	d := &diskBuffer{dir: dir, open: map[*segment]bool{}}
	return d, chunk, nil
}

func (d *diskBuffer) put(data []byte) (*diskPack, error) {
	d.mu.Lock()
	g := d.cur
	d.mu.Unlock()
	if g == nil {
		f, err := os.CreateTemp(d.dir, ".backupzit-tape-*")
		if err != nil {
			return nil, err
		}
		g = &segment{f: f, path: f.Name()}
		if os.Remove(g.path) == nil {
			g.path = ""
		}
		d.mu.Lock()
		d.cur, d.open[g] = g, true
		d.mu.Unlock()
	}
	// Only put changes size while the segment is the current one with
	// packs pending; get empties it under the lock.
	d.mu.Lock()
	off := g.size
	g.pending++ // keeps get from emptying it meanwhile
	d.mu.Unlock()
	_, err := g.f.WriteAt(data, off)
	d.mu.Lock()
	defer d.mu.Unlock()
	if err != nil {
		g.pending--
		return nil, err
	}
	g.size = off + int64(len(data))
	if g.size >= segmentSize {
		g.sealed, d.cur = true, nil
	}
	return &diskPack{seg: g, off: off, size: len(data), crc: crc32.Checksum(data, crcTable)}, nil
}

// get reads a pack back and frees its place. A pack that is not what was
// put there must not reach the tape: the tape's own checksum is made from
// what get returns and would call it good.
func (d *diskBuffer) get(p *diskPack) ([]byte, error) {
	b := make([]byte, p.size)
	if _, err := p.seg.f.ReadAt(b, p.off); err != nil {
		return nil, fmt.Errorf("read the buffer folder %s: %w", d.dir, err)
	}
	if crc32.Checksum(b, crcTable) != p.crc {
		return nil, fmt.Errorf("the buffer folder %s returned other data than was written to it (failing disk?)", d.dir)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	g := p.seg
	g.pending--
	if g.pending == 0 {
		if g.sealed {
			delete(d.open, g)
			g.close()
		} else if g.f.Truncate(0) == nil {
			g.size = 0
		}
	}
	return b, nil
}

func (d *diskBuffer) close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for g := range d.open {
		g.close()
	}
	d.open, d.cur = map[*segment]bool{}, nil
}

var errBufferSmall = errors.New("not enough free space")
