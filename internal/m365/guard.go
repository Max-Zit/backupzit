package m365

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

// A download from Microsoft Graph that stops making progress must end with
// an error for its item (#190): twice a full-tenant backup spun for days in
// the reader of a mail message's MIME content (one goroutine at 100 % CPU,
// counters frozen, cancel not seen), and the run looked healthy.
var (
	// itemIdle is how long a download may deliver no byte.
	itemIdle = 5 * time.Minute
	// maxEmptyReads is how many reads in a row may return nothing without
	// an error (io.Reader allows it, but only now and then).
	maxEmptyReads = 1000
)

var errNoProgress = errors.New("the download from Microsoft 365 stopped making progress")

// errCutOff: the connection ended before the content did. The chunker takes
// io.ErrUnexpectedEOF for a short read and would ask again without end, so a
// download must never return that error (the likely cause of #190).
var errCutOff = errors.New("the download from Microsoft 365 was cut off")

// guardedReader ends a download that stalls: a read that waits itemIdle
// without a byte cancels the download (which unblocks it), and after
// maxEmptyReads empty reads in a row it fails. Every read first checks the
// run's context, so cancelling the run takes effect at once. The timer
// runs only while a read waits: time spent storing the data (a slow or
// stalled storage, a speed limit) is not the download's.
type guardedReader struct {
	ctx    context.Context
	cancel context.CancelFunc
	r      io.ReadCloser
	timer  *time.Timer
	empty  int

	mu   sync.Mutex
	idle bool // the timer fired
}

// guardDownload wraps the body of a download opened with ctx; cancel
// cancels that download.
func guardDownload(ctx context.Context, cancel context.CancelFunc, r io.ReadCloser) *guardedReader {
	g := &guardedReader{ctx: ctx, cancel: cancel, r: r}
	g.timer = time.AfterFunc(itemIdle, func() {
		g.mu.Lock()
		g.idle = true
		g.mu.Unlock()
		cancel()
	})
	g.timer.Stop() // armed by each read
	return g
}

func (g *guardedReader) stalled() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.idle
}

func (g *guardedReader) Read(p []byte) (int, error) {
	if g.stalled() {
		return 0, fmt.Errorf("%w: no data for %s", errNoProgress, itemIdle)
	}
	if err := g.ctx.Err(); err != nil {
		return 0, err
	}
	g.timer.Reset(itemIdle)
	n, err := g.r.Read(p)
	g.timer.Stop()
	switch {
	case n > 0:
		g.empty = 0
	case err == nil:
		g.empty++
		if g.empty >= maxEmptyReads {
			return 0, fmt.Errorf("%w: %d empty reads in a row", errNoProgress, g.empty)
		}
	}
	if err != nil && g.stalled() {
		return n, fmt.Errorf("%w: no data for %s", errNoProgress, itemIdle)
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return n, errCutOff
	}
	return n, err
}

func (g *guardedReader) Close() error {
	g.timer.Stop()
	g.cancel()
	return g.r.Close()
}
