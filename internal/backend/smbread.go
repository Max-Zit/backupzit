package backend

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
	"sync"
	"time"
)

// Reads from an SMB share or an SFTP server (#71).
//
// A restore reads many blocks of one pack in a row; opening and closing the
// file for each cost two extra round trips per block. So the handles of
// recently read packs stay open, at most handleCacheSize of them. go-smb2
// opens files without delete sharing, and SFTP servers on Windows refuse to
// delete a file that is open: while a handle is open, a prune of another
// agent or of the console could not delete that pack (sharing violation).
// A handle is therefore closed when it has not been used for handleIdle,
// before the pack is saved or removed through this backend, after a failed
// read, and when the backend closes.

// cachedFile is what a read needs of an open file (tests use their own).
type cachedFile interface {
	io.ReaderAt
	io.Closer
	Stat() (fs.FileInfo, error)
}

const (
	handleCacheSize = 8
	handleIdle      = 2 * time.Second
	// oneReadMax is the largest object read with one ReadAt sized from the
	// file (go-smb2 splits it into requests of the largest size the server
	// takes); io.ReadAll grew its buffer in small steps. A larger or
	// negative size, as a planted sparse file or an odd server may report,
	// is read as a stream instead of being allocated at once.
	oneReadMax = 512 << 20
)

type cachedHandle struct {
	f       cachedFile
	refs    int
	used    uint64    // order of use, for evicting the oldest
	idle    time.Time // when the last read ended
	evicted bool      // out of the cache: closed when its last read ends
}

// handleCache is the cache of open pack handles of one SMB backend.
type handleCache struct {
	mu       sync.Mutex
	open     map[string]*cachedHandle
	seq      uint64
	sweeping bool
	idleFor  time.Duration // 0: handleIdle (tests shorten it)
	closed   bool
	epoch    uint64 // counts reset: the connection the handles belong to
}

// reset drops every handle: they belong to a connection that is gone. One
// opened on it by a read still running is not kept either.
func (c *handleCache) reset() {
	c.mu.Lock()
	c.epoch++
	var drop []cachedFile
	for n, h := range c.open {
		drop = c.dropLocked(n, h, drop)
	}
	c.mu.Unlock()
	closeAll(drop)
}

func (c *handleCache) idleTime() time.Duration {
	if c.idleFor > 0 {
		return c.idleFor
	}
	return handleIdle
}

func (s *SMB) openFile(name string) (cachedFile, error) {
	if s.openRO != nil {
		return s.openRO(name)
	}
	return s.sh().Open(s.p(name))
}

// The handle cache behind the four entry points; SFTP shares it.
func (s *SMB) acquire(name string) (*cachedHandle, error) { return s.handles.acquire(name, s.openFile) }
func (s *SMB) release(h *cachedHandle)                    { s.handles.release(h) }
func (s *SMB) forget(name string)                         { s.handles.forget(name) }
func (s *SMB) closeHandles()                              { s.handles.closeHandles() }

// acquire returns an open handle of name. Only packs (which never change
// once written) are kept open; other objects are opened for one read.
func (c *handleCache) acquire(name string, open func(string) (cachedFile, error)) (*cachedHandle, error) {
	if !strings.HasPrefix(name, "data/") {
		f, err := open(name)
		if err != nil {
			return nil, err
		}
		return &cachedHandle{f: f, refs: 1, evicted: true}, nil
	}
	c.mu.Lock()
	if h := c.open[name]; h != nil {
		h.refs++
		c.seq++
		h.used = c.seq
		c.mu.Unlock()
		return h, nil
	}
	epoch := c.epoch
	c.mu.Unlock()
	f, err := open(name)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	if h := c.open[name]; h != nil { // another read opened it meanwhile
		h.refs++
		c.mu.Unlock()
		_ = f.Close()
		return h, nil
	}
	c.seq++
	h := &cachedHandle{f: f, refs: 1, used: c.seq, evicted: c.closed || epoch != c.epoch}
	var drop []cachedFile
	if !h.evicted {
		if c.open == nil {
			c.open = map[string]*cachedHandle{}
		}
		c.open[name] = h
		for len(c.open) > handleCacheSize {
			oldName, old := "", (*cachedHandle)(nil)
			for n, o := range c.open {
				if o != h && (old == nil || o.used < old.used) {
					oldName, old = n, o
				}
			}
			drop = c.dropLocked(oldName, old, drop)
		}
	}
	c.mu.Unlock()
	closeAll(drop)
	return h, nil
}

// dropLocked takes a handle out of the cache. An idle one is added to drop
// for the caller to close after unlocking; one in use is closed when its
// last read ends.
func (c *handleCache) dropLocked(name string, h *cachedHandle, drop []cachedFile) []cachedFile {
	delete(c.open, name)
	h.evicted = true
	if h.refs == 0 {
		drop = append(drop, h.f)
	}
	return drop
}

func closeAll(files []cachedFile) {
	for _, f := range files {
		_ = f.Close()
	}
}

// release ends one read of h: the last one closes an evicted handle and
// arms the sweep for the others.
func (c *handleCache) release(h *cachedHandle) {
	c.mu.Lock()
	h.refs--
	closeIt := h.refs == 0 && h.evicted
	if h.refs == 0 && !h.evicted {
		h.idle = time.Now()
		c.armSweepLocked()
	}
	c.mu.Unlock()
	if closeIt {
		_ = h.f.Close()
	}
}

// armSweepLocked makes sure a sweep will close the handles left idle.
func (c *handleCache) armSweepLocked() {
	if c.sweeping || len(c.open) == 0 {
		return
	}
	c.sweeping = true
	time.AfterFunc(c.idleTime(), c.sweep)
}

func (c *handleCache) sweep() {
	c.mu.Lock()
	c.sweeping = false
	var drop []cachedFile
	for n, h := range c.open {
		if h.refs == 0 && time.Since(h.idle) >= c.idleTime() {
			drop = c.dropLocked(n, h, drop)
		}
	}
	c.armSweepLocked() // for the handles still in use or idle for less
	c.mu.Unlock()
	closeAll(drop)
}

// forget closes the handle of name (now, or when its last read ends).
func (c *handleCache) forget(name string) {
	c.mu.Lock()
	var drop []cachedFile
	if h := c.open[name]; h != nil {
		drop = c.dropLocked(name, h, nil)
	}
	c.mu.Unlock()
	closeAll(drop)
}

// closeHandles closes every cached handle; reads still running close
// theirs when they end.
func (c *handleCache) closeHandles() {
	c.mu.Lock()
	c.closed = true
	var drop []cachedFile
	for n, h := range c.open {
		drop = c.dropLocked(n, h, drop)
	}
	c.mu.Unlock()
	closeAll(drop)
}

// readWhole reads an open file: with one ReadAt when its size is known and
// not too large, else as a stream. limit < 0 means no limit.
func readWhole(f cachedFile, name string, limit int64) ([]byte, error) {
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	size := fi.Size()
	if limit >= 0 && size > limit {
		return nil, tooLarge(name, limit)
	}
	if size < 0 || size > oneReadMax {
		r := io.NewSectionReader(f, 0, 1<<62)
		if limit >= 0 {
			return readMax(r, name, limit)
		}
		return io.ReadAll(r)
	}
	buf := make([]byte, size)
	n, err := f.ReadAt(buf, 0)
	if n == len(buf) {
		return buf, nil
	}
	if err == nil || errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	return nil, fmt.Errorf("read %s: %w", name, err)
}
