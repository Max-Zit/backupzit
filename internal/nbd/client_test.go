package nbd

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math/rand"
	"net"
	"testing"
	"time"
)

func serveDisk(t *testing.T, data io.ReaderAt, size int64) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go NewServer(Export{Name: "d", Size: size, Data: data}).Serve(l)
	return l.Addr().String()
}

func TestClientRead(t *testing.T) {
	disk := make([]byte, 9<<20+512)
	rand.New(rand.NewSource(1)).Read(disk)
	c, err := Dial(context.Background(), serveDisk(t, bytes.NewReader(disk), int64(len(disk))), "d")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if c.Size() != uint64(len(disk)) || c.CanTrim() {
		t.Fatalf("size %d, trim %v", c.Size(), c.CanTrim())
	}
	for _, r := range []struct{ off, n int }{{0, len(disk)}, {1, 5}, {1 << 20, 7<<20 + 13}, {len(disk) - 10, 10}} {
		buf := make([]byte, r.n)
		if n, err := c.ReadAt(buf, int64(r.off)); n != r.n || err != nil || !bytes.Equal(buf, disk[r.off:r.off+r.n]) {
			t.Fatalf("read %+v: %d %v", r, n, err)
		}
	}
	buf := make([]byte, 100)
	if n, err := c.ReadAt(buf, int64(len(disk)-10)); n != 10 || err != io.EOF || !bytes.Equal(buf[:10], disk[len(disk)-10:]) {
		t.Fatalf("read over the end: %d %v", n, err)
	}
	if n, err := c.ReadAt(buf, int64(len(disk))); n != 0 || err != io.EOF {
		t.Fatalf("read behind the end: %d %v", n, err)
	}
	if _, err := Dial(context.Background(), serveDisk(t, bytes.NewReader(disk), 5), "other"); err == nil {
		t.Fatal("unknown export opened")
	}
}

type badDisk struct{ from int64 }

func (b badDisk) ReadAt(p []byte, off int64) (int, error) {
	if off >= b.from {
		return 0, errors.New("broken")
	}
	return len(p), nil
}

// A read error of the server gives no data, and the connection goes on.
func TestClientReadError(t *testing.T) {
	c, err := Dial(context.Background(), serveDisk(t, badDisk{8 << 20}, 64<<20), "d")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if n, err := c.ReadAt(make([]byte, 60<<20), 0); n != 0 || err == nil || errors.Is(err, io.EOF) {
		t.Fatalf("read of a broken disk: %d %v", n, err)
	}
	if n, err := c.ReadAt(make([]byte, 4<<20), 0); n != 4<<20 || err != nil {
		t.Fatalf("read after the error: %d %v", n, err)
	}
}

type stuckDisk struct{ release chan struct{} }

func (s stuckDisk) ReadAt(p []byte, _ int64) (int, error) { <-s.release; return len(p), nil }

// Cancelling the context ends a read that hangs.
func TestClientCancel(t *testing.T) {
	s := stuckDisk{make(chan struct{})}
	defer close(s.release)
	ctx, cancel := context.WithCancel(context.Background())
	c, err := Dial(ctx, serveDisk(t, s, 1<<20), "d")
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(100*time.Millisecond, cancel)
	if _, err := c.ReadAt(make([]byte, 10), 0); err == nil || err == io.EOF {
		t.Fatalf("cancelled read: %v", err)
	}
	c.Close()
}

// A connection that ends in the middle is an error, never the end of the
// disk; a server with trim gets it in pieces.
func TestClientTrimAndCut(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	const size = 3 << 30
	type trim struct {
		off uint64
		n   uint32
	}
	trims := make(chan trim, 10)
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		be := binary.BigEndian
		w := func(v ...any) {
			for _, x := range v {
				binary.Write(c, be, x)
			}
		}
		w(uint64(nbdMagic), uint64(optMagic), uint16(flagFixedNew))
		io.ReadFull(c, make([]byte, 4+16+4+1+2)) // flags, option header, name "d"
		info := be.AppendUint16(nil, infoExport)
		info = be.AppendUint64(info, size)
		info = be.AppendUint16(info, tflagHasFlags|tflagSendTrim)
		w(uint64(replyMagicOpt), uint32(optGo), uint32(repInfo), uint32(len(info)), info)
		w(uint64(replyMagicOpt), uint32(optGo), uint32(repAck), uint32(0))
		for {
			h := make([]byte, 28)
			if _, err := io.ReadFull(c, h); err != nil {
				return
			}
			w(uint32(simpleReply), uint32(0), be.Uint64(h[8:]))
			if be.Uint16(h[6:]) == cmdRead {
				w(make([]byte, 100)) // and then nothing more
				return
			}
			trims <- trim{be.Uint64(h[16:]), be.Uint32(h[24:])}
		}
	}()
	c, err := Dial(context.Background(), l.Addr().String(), "d")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if !c.CanTrim() {
		t.Fatal("no trim")
	}
	if err := c.Trim(512, 1<<30+1024); err != nil {
		t.Fatal(err)
	}
	if a, b := <-trims, <-trims; a != (trim{512, 1 << 30}) || b != (trim{512 + 1<<30, 1024}) {
		t.Fatalf("trims %v %v", a, b)
	}
	if c.Trim(size, 1) == nil {
		t.Fatal("trim behind the end")
	}
	for range 2 {
		if n, err := c.ReadAt(make([]byte, 4096), 0); n != 0 || err == nil || errors.Is(err, io.EOF) {
			t.Fatalf("cut off read: %d %v", n, err)
		}
	}
}
