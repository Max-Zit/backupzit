package nbd

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

// clientChunk is one read request; clientDepth how many are under way at
// once (QEMU works on up to 16 of a connection in parallel).
const (
	clientChunk = 2 << 20
	clientDepth = 16
	trimChunk   = 1 << 30
)

// clientTimeout bounds one ReadAt or Trim: a server that no longer answers
// must not hold a backup up for ever.
const clientTimeout = 10 * time.Minute

// Client reads one export of an NBD server. Its methods may be called from
// several goroutines; one request runs at a time.
type Client struct {
	mu    sync.Mutex
	c     net.Conn
	r     *bufio.Reader
	size  uint64
	flags uint16
	next  uint64
	err   error // the connection is of no use any more
	stop  func() bool
}

// Dial opens an export; addr is "host:port" or "unix:/path". Cancelling ctx
// ends the connection, also in the middle of a read.
func Dial(ctx context.Context, addr, export string) (*Client, error) {
	network, address := "tcp", addr
	if len(addr) > 5 && addr[:5] == "unix:" {
		network, address = "unix", addr[5:]
	}
	d := net.Dialer{Timeout: 30 * time.Second}
	c, err := d.DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	cl := &Client{c: c, r: bufio.NewReaderSize(c, 256<<10)}
	cl.stop = context.AfterFunc(ctx, func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(time.Minute))
	if err := cl.handshake(export); err != nil {
		cl.stop()
		_ = c.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	_ = c.SetDeadline(time.Time{})
	return cl, nil
}

func (c *Client) handshake(export string) error {
	b := &blockClient{r: c.r, w: c.c}
	var magic, opt uint64
	var flags uint16
	if err := b.read(&magic, &opt, &flags); err != nil {
		return fmt.Errorf("handshake: %w", err)
	}
	if magic != nbdMagic || opt != optMagic || flags&flagFixedNew == 0 {
		return errors.New("not an NBD server with the fixed newstyle handshake")
	}
	cflags := uint32(flagFixedNew)
	if flags&flagNoZeroes != 0 {
		cflags |= clientNoZeroes
	}
	if err := b.write(cflags); err != nil {
		return err
	}
	data := binary.BigEndian.AppendUint32(nil, uint32(len(export))) // #nosec G115 -- export names are short
	data = append(data, export...)
	data = binary.BigEndian.AppendUint16(data, 0) // no extra information requests
	if err := b.option(optGo, data); err != nil {
		return err
	}
	for {
		typ, data, err := b.optReply(optGo)
		if err != nil {
			return err
		}
		if typ == repAck {
			break
		}
		if typ == repInfo && len(data) >= 12 && binary.BigEndian.Uint16(data) == infoExport {
			c.size = binary.BigEndian.Uint64(data[2:])
			c.flags = binary.BigEndian.Uint16(data[10:])
		}
	}
	if c.size == 0 {
		return errors.New("the export has no size")
	}
	return nil
}

// Size is the size of the export.
func (c *Client) Size() uint64 { return c.size }

// CanTrim tells whether the server takes Trim.
func (c *Client) CanTrim() bool { return c.flags&tflagSendTrim != 0 && c.flags&tflagReadOnly == 0 }

func (c *Client) request(typ uint16, handle, off uint64, n uint32) error {
	var h [28]byte
	binary.BigEndian.PutUint32(h[0:], requestMagic)
	binary.BigEndian.PutUint16(h[6:], typ)
	binary.BigEndian.PutUint64(h[8:], handle)
	binary.BigEndian.PutUint64(h[16:], off)
	binary.BigEndian.PutUint32(h[24:], n)
	_, err := c.c.Write(h[:])
	return err
}

// reply reads the header of a simple reply.
func (c *Client) reply() (code uint32, handle uint64, err error) {
	var h [16]byte
	if _, err := io.ReadFull(c.r, h[:]); err != nil {
		return 0, 0, err
	}
	if m := binary.BigEndian.Uint32(h[0:]); m != simpleReply {
		return 0, 0, fmt.Errorf("unexpected reply (magic %#x)", m)
	}
	return binary.BigEndian.Uint32(h[4:]), binary.BigEndian.Uint64(h[8:]), nil
}

// broken ends the connection: what is still under way on it can no longer
// be told apart from the next answers.
func (c *Client) broken(err error) error {
	if errors.Is(err, io.EOF) {
		// Never io.EOF: a reader takes that for the end of the disk.
		err = io.ErrUnexpectedEOF
	}
	c.err = fmt.Errorf("NBD connection: %w", err)
	_ = c.c.Close()
	return c.err
}

// ReadAt reads from the export. Data is returned only complete: any error
// gives 0 bytes, except the end of the disk (io.EOF).
func (c *Client) ReadAt(p []byte, off int64) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return 0, c.err
	}
	if off < 0 {
		return 0, errors.New("negative offset")
	}
	start := uint64(off)
	if start >= c.size {
		return 0, io.EOF
	}
	short := uint64(len(p)) > c.size-start
	if short {
		p = p[:c.size-start]
	}
	if len(p) == 0 {
		return 0, nil
	}
	_ = c.c.SetDeadline(time.Now().Add(clientTimeout))
	first := c.next
	chunks := uint64((len(p) + clientChunk - 1) / clientChunk) // #nosec G115 -- a buffer's length
	c.next += chunks
	part := func(k uint64) []byte {
		b := p[k*clientChunk:]
		return b[:min(len(b), clientChunk)]
	}
	var sent, done uint64
	got := make([]bool, chunks)
	var refused error
	for done < sent || (sent < chunks && refused == nil) {
		for sent < chunks && sent-done < clientDepth && refused == nil {
			if err := c.request(cmdRead, first+sent, start+sent*clientChunk, uint32(len(part(sent)))); err != nil { // #nosec G115 -- at most clientChunk
				return 0, c.broken(err)
			}
			sent++
		}
		code, handle, err := c.reply()
		if err != nil {
			return 0, c.broken(err)
		}
		k := handle - first
		if k >= sent || got[k] {
			return 0, c.broken(fmt.Errorf("answer to an unknown request %d", handle))
		}
		got[k] = true
		done++
		if code != 0 {
			if refused == nil {
				refused = fmt.Errorf("NBD read at %d: server error %d", start+k*clientChunk, code)
			}
			continue
		}
		if _, err := io.ReadFull(c.r, part(k)); err != nil {
			return 0, c.broken(err)
		}
	}
	if refused != nil {
		return 0, refused
	}
	if short {
		return len(p), io.EOF
	}
	return len(p), nil
}

// Trim tells the server that a range is not needed any more.
func (c *Client) Trim(off, n uint64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return c.err
	}
	if off > c.size || n > c.size-off {
		return errors.New("trim beyond the end of the disk")
	}
	_ = c.c.SetDeadline(time.Now().Add(clientTimeout))
	for n > 0 {
		k := min(n, trimChunk)
		h := c.next
		c.next++
		if err := c.request(cmdTrim, h, off, uint32(k)); err != nil {
			return c.broken(err)
		}
		code, handle, err := c.reply()
		if err != nil {
			return c.broken(err)
		}
		if handle != h {
			return c.broken(fmt.Errorf("answer to an unknown request %d", handle))
		}
		if code != 0 {
			return fmt.Errorf("NBD trim at %d: server error %d", off, code)
		}
		off, n = off+k, n-k
	}
	return nil
}

// Close ends the session.
func (c *Client) Close() error {
	c.stop()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return nil
	}
	c.err = net.ErrClosed
	_ = c.c.SetDeadline(time.Now().Add(5 * time.Second))
	_ = c.request(cmdDisc, 0, 0, 0)
	return c.c.Close()
}
