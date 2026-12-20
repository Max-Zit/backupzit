package tape

import (
	"context"
	"sync"
)

// Spooling keeps the drive streaming: a tape drive writes at a fixed
// speed (LTO-5 about 140 MB/s, at least about 40 MB/s with speed
// matching); fed more slowly, block by block as the copy produces packs,
// it stops, rewinds a little and starts again all the time ("shoe
// shining", #124), which is slow and wears drive and tape. Packs are
// therefore collected in memory and written in bursts: writing starts
// when spoolStart bytes wait (or the session ends) and goes on until the
// spool is empty; the copy waits only when spoolMax bytes wait.
var (
	spoolStart int64 = 256 << 20
	spoolMax   int64 = 512 << 20
)

type spoolItem struct {
	name string
	data []byte
}

// spool writes packs to a Writer from its own goroutine.
type spool struct {
	w      *Writer
	ctx    context.Context
	cancel context.CancelFunc

	start, max int64 // burst start and limit for this computer

	mu      sync.Mutex
	cond    *sync.Cond
	items   []spoolItem
	bytes   int64
	closing bool // the session ends: write everything that waits
	err     error
	exited  chan struct{}
}

func newSpool(ctx context.Context, w *Writer) *spool {
	s := &spool{w: w, exited: make(chan struct{})}
	s.start, s.max = spoolSizes(totalMemory())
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

// add queues a pack; it waits while the spool is full and returns the
// error of an earlier write.
func (s *spool) add(ctx context.Context, name string, data []byte) error {
	// A cancelled run must not wait for the writer (it may wait for a tape).
	stopWake := context.AfterFunc(ctx, func() {
		s.mu.Lock()
		s.cond.Broadcast()
		s.mu.Unlock()
	})
	defer stopWake()
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.err == nil && ctx.Err() == nil && s.bytes > 0 && s.bytes+int64(len(data)) > s.max {
		s.cond.Wait()
	}
	if s.err != nil {
		return s.err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.items = append(s.items, spoolItem{name, data})
	s.bytes += int64(len(data))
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
}

func (s *spool) run() {
	defer close(s.exited)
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
		// Write until the spool is empty.
		for s.err == nil && len(s.items) > 0 {
			it := s.items[0]
			s.items[0] = spoolItem{}
			s.items = s.items[1:]
			s.mu.Unlock()
			err := s.w.WriteObject(s.ctx, it.name, it.data)
			s.mu.Lock()
			s.bytes -= int64(len(it.data))
			if err != nil && s.err == nil {
				s.err = err
			}
			s.cond.Broadcast()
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
