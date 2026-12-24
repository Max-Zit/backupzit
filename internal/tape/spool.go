package tape

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"sync"
	"time"
)

// Spooling keeps the drive streaming: a tape drive writes at a fixed
// speed (LTO-5 about 140 MB/s, at least about 40 MB/s with speed
// matching); fed more slowly, block by block as the copy produces packs,
// it stops, rewinds a little and starts again all the time ("shoe
// shining", #124), which is slow and wears drive and tape. Packs are
// therefore collected in memory and written in bursts: writing starts
// when spoolStart bytes wait (or the session ends) and goes on until the
// spool is empty; the copy waits only when spoolMax bytes wait. With a
// buffer folder (buffer.go) the packs wait there, in larger chunks.
var (
	spoolStart int64 = 256 << 20
	spoolMax   int64 = 512 << 20
)

type spoolItem struct {
	name string
	size int64
	data []byte    // in memory, or
	disk *diskPack // in the buffer folder
}

// BufferOptions let the packs of a session wait in a folder on a fast disk
// ("": in memory) until Chunk bytes can go to tape in one go.
type BufferOptions struct {
	Dir   string
	Chunk int64
	Log   func(msg string, args ...any)
}

// spool writes packs to a Writer from its own goroutine.
type spool struct {
	w      *Writer
	ctx    context.Context
	cancel context.CancelFunc

	start, max int64 // burst start and limit for this computer

	mu      sync.Mutex
	cond    *sync.Cond
	disk    *diskBuffer // nil: the packs wait in memory
	diskOff bool        // the folder failed: no further packs go there
	note    string      // why the buffer folder was not used as asked
	log     func(msg string, args ...any)
	items   []*spoolItem
	bytes   int64
	closing bool // the session ends: write everything that waits
	err     error
	exited  chan struct{}
}

func newSpool(ctx context.Context, w *Writer, o BufferOptions) *spool {
	s := &spool{w: w, exited: make(chan struct{}), log: o.Log}
	s.start, s.max = spoolSizes(totalMemory())
	if o.Dir != "" {
		s.useDisk(o)
	}
	// Not ended with the call that started it (a pack upload may carry
	// its own deadline): drain or stop ends it, as the session ends.
	s.ctx, s.cancel = context.WithCancel(context.WithoutCancel(ctx))
	s.cond = sync.NewCond(&s.mu)
	go s.run()
	go func() { // a cancelled run wakes everyone up
		select {
		case <-s.ctx.Done():
			s.mu.Lock()
			if s.err == nil {
				s.err = s.ctx.Err()
			}
			s.cond.Broadcast()
			s.mu.Unlock()
		case <-s.exited:
		}
	}()
	return s
}

// useDisk lets the packs wait in the buffer folder. A folder that cannot be
// used does not fail the copy: the packs wait in memory, and the note says so.
func (s *spool) useDisk(o BufferOptions) {
	d, chunk, err := openDiskBuffer(o.Dir, o.Chunk)
	if err == nil && chunk <= s.start {
		err = errBufferSmall
	}
	if err != nil {
		s.note = fmt.Sprintf("buffer folder %s not used: %v", o.Dir, plainErr(err))
		return
	}
	if chunk < o.Chunk {
		s.note = fmt.Sprintf("little free space in the buffer folder %s: written in chunks of %.1f GiB", o.Dir, float64(chunk)/(1<<30))
	}
	s.disk, s.start, s.max = d, chunk, 2*chunk
}

// plainErr is err without the path it names: the message has the folder.
func plainErr(err error) error {
	var p *fs.PathError
	if errors.As(err, &p) {
		return p.Err
	}
	return err
}

// store puts a pack into the buffer folder. When that fails (a full disk)
// the packs wait in memory from now on: with the limits of the memory
// buffer, what waits in the folder goes to tape at once.
func (s *spool) store(it *spoolItem, data []byte) {
	if s.disk != nil && !s.diskOff {
		p, err := s.disk.put(data)
		if err == nil {
			it.disk = p
			return
		}
		s.mu.Lock()
		s.diskOff = true
		s.start, s.max = spoolSizes(totalMemory())
		s.note = fmt.Sprintf("buffer folder %s not used any more: %v", s.disk.dir, plainErr(err))
		s.cond.Broadcast()
		s.mu.Unlock()
	}
	// The caller may reuse data.
	it.data = bytes.Clone(data)
}

// add queues a pack; it waits while the spool is full and returns the
// error of an earlier write. It is not called twice at the same time, nor
// together with drain or stop.
func (s *spool) add(ctx context.Context, name string, data []byte) error {
	// A cancelled run must not wait for the writer (it may wait for a tape).
	stopWake := context.AfterFunc(ctx, func() {
		s.mu.Lock()
		s.cond.Broadcast()
		s.mu.Unlock()
	})
	defer stopWake()
	s.mu.Lock()
	for s.err == nil && ctx.Err() == nil && s.bytes > 0 && s.bytes+int64(len(data)) > s.max {
		s.cond.Wait()
	}
	err := s.err
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	it := &spoolItem{name: name, size: int64(len(data))}
	s.store(it, data)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	s.items = append(s.items, it)
	s.bytes += it.size
	s.cond.Broadcast()
	return nil
}

// drain writes everything that waits and stops the goroutine; it returns
// the first write error.
func (s *spool) drain() error {
	s.mu.Lock()
	s.closing = true
	s.cond.Broadcast()
	s.mu.Unlock()
	<-s.exited
	s.cancel()
	s.closeDisk()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// stop drops what waits and stops the goroutine (a failed session).
func (s *spool) stop() {
	s.mu.Lock()
	if s.err == nil {
		s.err = context.Canceled
	}
	s.items, s.bytes = nil, 0
	s.cond.Broadcast()
	s.mu.Unlock()
	s.cancel()
	<-s.exited
	s.closeDisk()
}

func (s *spool) closeDisk() {
	if s.disk != nil {
		s.disk.close()
	}
}

// load is the data of a pack that waits.
func (s *spool) load(it *spoolItem) ([]byte, error) {
	if it.disk == nil {
		return it.data, nil
	}
	return s.disk.get(it.disk)
}

// ahead is the pack after the one being written, read from the buffer
// folder meanwhile, so the drive does not wait for the disk.
type ahead struct {
	it   *spoolItem
	data []byte
	err  error
	done chan struct{}
}

func (s *spool) readAhead(it *spoolItem) *ahead {
	a := &ahead{it: it, done: make(chan struct{})}
	go func() {
		defer close(a.done)
		a.data, a.err = s.load(it)
	}()
	return a
}

func (s *spool) run() {
	defer close(s.exited)
	var next *ahead
	defer func() {
		if next != nil {
			<-next.done // it reads from a file that is closed after this
		}
	}()
	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		// Wait for a burst: enough data, or the end of the session.
		for s.err == nil && !s.closing && s.bytes < s.start {
			s.cond.Wait()
		}
		if s.err != nil || len(s.items) == 0 {
			return
		}
		began, written := time.Now(), int64(0)
		// Write until the spool is empty.
		for s.err == nil && len(s.items) > 0 {
			it := s.items[0]
			s.items[0] = nil
			s.items = s.items[1:]
			cur := next
			next = nil
			if len(s.items) > 0 && s.items[0].disk != nil {
				next = s.readAhead(s.items[0])
			}
			s.mu.Unlock()
			var data []byte
			var err error
			if cur != nil && cur.it == it {
				<-cur.done
				data, err = cur.data, cur.err
			} else {
				data, err = s.load(it)
			}
			if err == nil {
				err = s.w.WriteObject(s.ctx, it.name, data)
			}
			s.mu.Lock()
			s.bytes = max(s.bytes-it.size, 0)
			written += it.size
			if err != nil && s.err == nil {
				s.err = err
			}
			s.cond.Broadcast()
		}
		if s.disk != nil && s.log != nil && s.err == nil {
			d := time.Since(began)
			s.log("tape: chunk written", "mib", written>>20, "seconds", int(d.Seconds()), "mib_per_second", int(float64(written)/(1<<20)/max(d.Seconds(), 0.001)))
		}
	}
}

// spoolSizes are the burst start and the limit of the spool for a computer
// with mem bytes of memory (0: unknown): at most an eighth of the memory,
// so a small tape host (2 GiB) is not pushed into swapping, and at least
// 32 MiB.
func spoolSizes(mem int64) (start, max int64) {
	max = spoolMax
	if mem > 0 && mem/8 < max {
		max = mem / 8
	}
	max = maxInt64(max, min(32<<20, spoolMax))
	start = min(spoolStart, max/2)
	return start, max
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
