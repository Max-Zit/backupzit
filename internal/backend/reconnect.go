package backend

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"
)

// SFTP and SMB backends hold one connection. When it was lost (a switch or
// server that restarted, a firewall that dropped it), every later request
// failed: a restore ended, and a VM running from its backup had read errors
// until its disk server was started again. Reads now connect again and are
// repeated. The new connection is made exactly like the first one: the same
// server, account and credentials, and the host key is checked again.
//
// Of the writes only packs (data/…) are repeated: a pack is named by the
// hash of its content and nothing names it before it is stored, so writing
// it twice stores the same bytes. All others fail as before: a lock, an
// index file or a snapshot written minutes later could name data that a
// prune removed after this client's lock expired, and a removal repeated
// after an unknown result could remove something written since.

// reconnectPauses are the waits before the attempts to connect again (a
// variable for tests): about three minutes in all, a restarting switch or
// server. The next read starts over.
var reconnectPauses = []time.Duration{0, 2 * time.Second, 5 * time.Second, 15 * time.Second, 30 * time.Second, time.Minute, time.Minute}

// lostRepeats is how often one request is repeated after its connection was
// lost and made again.
const lostRepeats = 3

// connectTimeout bounds one attempt: a server that accepts the connection
// and then says nothing must not hold every reader.
const connectTimeout = time.Minute

// ErrConnectionLost marks a request whose connection was lost and could not
// be made again after the attempts above: trying again at once would only
// wait as long once more.
var ErrConnectionLost = errors.New("the connection to the storage was lost and could not be made again")

// errBackendClosed: the backend was closed while it connected.
var errBackendClosed = errors.New("the storage connection was closed")

// reconnector makes a backend's connection again, once for all requests
// that wait for it.
type reconnector struct {
	loc string // for the log
	// dial connects like the first time and puts the new connection in
	// place; nil: the backend cannot connect again (tests).
	dial func(ctx context.Context) error
	// lost tells whether err means that the connection is gone.
	lost func(err error) bool

	once sync.Once
	turn chan struct{} // held while connecting
	stop chan struct{} // closed by shut

	mu       sync.Mutex
	gen      uint64 // number of the connection in use
	failed   error  // why the last attempts failed, at failedAt
	failedAt time.Time
	closed   bool
}

func (c *reconnector) init() {
	c.once.Do(func() { c.turn, c.stop = make(chan struct{}, 1), make(chan struct{}) })
}

func (c *reconnector) current() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gen
}

// do runs f, which must use the connection of the moment, and again after
// connecting anew when the connection was lost.
func (c *reconnector) do(ctx context.Context, f func() error) error {
	for i := 0; ; i++ {
		gen := c.current()
		err := f()
		if err == nil || c.dial == nil || i == lostRepeats || ctx.Err() != nil || !c.lost(err) {
			return err
		}
		if cerr := c.again(ctx, gen); cerr != nil {
			return fmt.Errorf("%w: %w (%w)", ErrConnectionLost, cerr, err)
		}
	}
}

// single runs f, a write that is not repeated. When the connection was lost
// f fails as it is, and a new one is made for the requests after it, such
// as the next refresh of a lock.
func (c *reconnector) single(f func() error) error {
	gen := c.current()
	err := f()
	if err != nil && c.dial != nil && c.lost(err) {
		go func() { _ = c.again(context.Background(), gen) }() // Close ends it
	}
	return err
}

// again replaces the connection number gen, unless another request did
// already.
func (c *reconnector) again(ctx context.Context, gen uint64) error {
	c.init()
	asked := time.Now()
	select {
	case c.turn <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	case <-c.stop:
		return errBackendClosed
	}
	defer func() { <-c.turn }()
	c.mu.Lock()
	now, failed, failedAt, closed := c.gen, c.failed, c.failedAt, c.closed
	c.mu.Unlock()
	switch {
	case closed:
		return errBackendClosed
	case now != gen:
		return nil
	case failed != nil && failedAt.After(asked):
		return failed // the attempts this request waited for: not all again
	}
	// Close ends the attempts too.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-c.stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	slog.Warn("the connection to the storage was lost, connecting again", "location", c.loc)
	var err error
	for i, pause := range reconnectPauses {
		if serr := waitFor(ctx, pause); serr != nil {
			err = serr
			break
		}
		dctx, dcancel := context.WithTimeout(ctx, connectTimeout)
		err = c.dial(dctx)
		dcancel()
		if err == nil {
			c.mu.Lock()
			c.gen++
			c.failed = nil
			c.mu.Unlock()
			slog.Info("connected to the storage again", "location", c.loc, "attempt", i+1)
			return nil
		}
		// A refused login or another host key is an answer: asking again
		// could lock the account.
		if ctx.Err() != nil || !unreachable(err) {
			break
		}
	}
	if ctx.Err() == nil { // else only this request gave up
		c.mu.Lock()
		c.failed, c.failedAt = err, time.Now()
		c.mu.Unlock()
		slog.Warn("could not connect to the storage again", "location", c.loc, "err", err)
	}
	return err
}

// shut ends attempts to connect; later ones fail.
func (c *reconnector) shut() {
	c.init()
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.closed = true
		close(c.stop)
	}
}

func waitFor(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// unreachable reports a failure of the network, as opposed to an answer of
// the server.
func unreachable(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) || connDropped(err) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed)
}
