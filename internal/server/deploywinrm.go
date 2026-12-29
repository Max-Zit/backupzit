package server

import (
	"bytes"
	"context"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"time"

	"github.com/masterzen/winrm"
)

// The WinRM library neither ends its requests with the context nor limits what
// it reads, and the machine at the other end may be anybody. So its connections
// are watched here: one that stays silent or sends far more than an
// installation needs is closed. An installation may take as long as it takes:
// the machine answers at least once a minute while it works.

const (
	// maxWinRMInput is what the machine may send during one installation: the
	// answers are a few KB each, and the library makes a tree of each one.
	maxWinRMInput = 4 << 20
	// winRMGrace is how long after the end of the context the library may still
	// tell the machine to stop.
	winRMGrace = 30 * time.Second
)

// winRMSilence is longer than the minute after which the machine answers a
// request for output that has none (shorter in tests).
var winRMSilence = 3 * time.Minute

var (
	errWinRMTooMuch    = errors.New("the machine sent more data than an installation needs; the connection was closed")
	errWinRMCompressed = errors.New("the machine sent a compressed answer, which WinRM does not do; the connection was closed")
)

type dialFunc = func(network, addr string) (net.Conn, error)

// winRMDialer opens the connections of one installation.
type winRMDialer struct {
	ctx     context.Context // ends winRMGrace after the one of the installation
	dial    dialFunc
	left    atomic.Int64
	bad     atomic.Pointer[error] // why no connection is opened any more
	silence time.Duration         // winRMSilence when it was made
}

// newWinRMDialer watches the connections that dial opens. close ends them all.
func newWinRMDialer(ctx context.Context, dial dialFunc) (d *winRMDialer, closeAll func()) {
	all, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() {
		t := time.AfterFunc(winRMGrace, cancel)
		context.AfterFunc(all, func() { t.Stop() })
	})
	d = &winRMDialer{ctx: all, dial: dial, silence: winRMSilence}
	d.left.Store(maxWinRMInput)
	return d, func() { stop(); cancel() }
}

func (d *winRMDialer) Dial(network, addr string) (net.Conn, error) {
	if err := d.refused(); err != nil {
		return nil, err
	}
	c, err := d.dial(network, addr)
	if err != nil {
		return nil, err
	}
	w := &winRMConn{Conn: c, d: d}
	w.stop = context.AfterFunc(d.ctx, func() { _ = c.Close() })
	return w, nil
}

func (d *winRMDialer) refused() error {
	if err := d.bad.Load(); err != nil {
		return *err
	}
	return d.ctx.Err()
}

func (d *winRMDialer) refuse(err error) error {
	d.bad.CompareAndSwap(nil, &err)
	return err
}

type winRMConn struct {
	net.Conn
	d    *winRMDialer
	stop func() bool
	tail []byte // the end of what was read, for a header name in two parts
}

func (c *winRMConn) Close() error {
	c.stop()
	return c.Conn.Close()
}

func (c *winRMConn) Write(p []byte) (int, error) {
	_ = c.SetWriteDeadline(time.Now().Add(c.d.silence))
	return c.Conn.Write(p)
}

func (c *winRMConn) Read(p []byte) (int, error) {
	_ = c.SetReadDeadline(time.Now().Add(c.d.silence))
	n, err := c.Conn.Read(p)
	if c.d.left.Add(-int64(n)) < 0 {
		_ = c.Close()
		return 0, c.d.refuse(errWinRMTooMuch)
	}
	// Go unpacks compressed answers by itself, and a few KB can become GB.
	if c.compressed(p[:n]) {
		_ = c.Close()
		return 0, c.d.refuse(errWinRMCompressed)
	}
	return n, err
}

var contentEncoding = []byte("content-encoding")

func (c *winRMConn) compressed(p []byte) bool {
	b := append(c.tail, bytes.ToLower(p)...)
	c.tail = append([]byte(nil), b[max(0, len(b)-len(contentEncoding)+1):]...)
	return bytes.Contains(b, contentEncoding)
}

// runWinRM runs a PowerShell script on the machine. Of its output the first
// maxDeployOutput bytes are kept.
func (d *winRMDialer) runWinRM(ctx context.Context, c *winrm.Client, script string) (out, errOut string, code int, err error) {
	cmd := winrm.Powershell(script)
	if cmd == "" {
		return "", "", 1, errors.New("cannot encode the given command")
	}
	var o, e lockedOutput
	code, err = c.RunWithContextWithInput(ctx, cmd, &o, &e, strings.NewReader(""))
	if bad := d.bad.Load(); bad != nil {
		err = *bad
	}
	return o.String(), e.String(), code, err
}
