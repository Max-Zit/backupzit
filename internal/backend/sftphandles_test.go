package backend

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/pkg/sftp"
)

// pipeRW joins a reader and a writer into the ReadWriteCloser the SFTP
// server wants.
type pipeRW struct {
	io.Reader
	io.WriteCloser
}

// newMemSFTP returns an SFTP backend talking to an in-memory SFTP server
// (no SSH connection: Close must not be called; closeTestSFTP ends it).
func newMemSFTP(t *testing.T) *SFTP {
	t.Helper()
	cr, sw := io.Pipe()
	sr, cw := io.Pipe()
	srv := sftp.NewRequestServer(pipeRW{sr, sw}, sftp.InMemHandler())
	go func() { _ = srv.Serve() }()
	c, err := sftp.NewClientPipe(cr, cw)
	if err != nil {
		t.Fatal(err)
	}
	s := &SFTP{client: c, root: "/repo"}
	t.Cleanup(func() {
		s.closeHandles()
		_ = srv.Close()
		_ = cr.Close() // ends the client's receiver
		_ = sw.Close()
		_ = c.Close()
	})
	return s
}

// Pack reads through SFTP keep their handle (#71, #147): blocks of one pack
// reuse it, at most handleCacheSize stay open, and a pack removed or saved
// through the backend is read from the storage again, never from a stale
// handle.
func TestSFTPPackHandles(t *testing.T) {
	ctx := context.Background()
	s := newMemSFTP(t)
	open := func() int {
		s.handles.mu.Lock()
		defer s.handles.mu.Unlock()
		return len(s.handles.open)
	}
	data := bytes.Repeat([]byte("0123456789abcdef"), 1024)
	if err := s.Save(ctx, "data/aa/p00", data); err != nil {
		t.Fatal(err)
	}
	for i := range 4 {
		b, err := s.LoadRange(ctx, "data/aa/p00", int64(i*16), 16)
		if err != nil || !bytes.Equal(b, data[i*16:i*16+16]) {
			t.Fatalf("read %d: %q %v", i, b, err)
		}
	}
	if tail, err := s.LoadRange(ctx, "data/aa/p00", -16, 16); err != nil || !bytes.Equal(tail, data[len(data)-16:]) {
		t.Fatalf("trailer: %q %v", tail, err)
	}
	if n := open(); n != 1 {
		t.Fatalf("%d handles open after reading one pack", n)
	}
	// Other objects are not kept open.
	if err := s.Save(ctx, "config", []byte("c")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadRange(ctx, "config", 0, 1); err != nil || open() != 1 {
		t.Fatalf("config read: %v, %d handles", err, open())
	}
	// Many packs: only the newest stay open.
	for i := 1; i < 20; i++ {
		name := fmt.Sprintf("data/aa/p%02d", i)
		if err := s.Save(ctx, name, data); err != nil {
			t.Fatal(err)
		}
		if _, err := s.LoadRange(ctx, name, 0, 16); err != nil {
			t.Fatal(err)
		}
	}
	if n := open(); n != handleCacheSize {
		t.Fatalf("%d handles open, want %d", n, handleCacheSize)
	}
	// A removed pack closes its handle and reads as not found.
	if err := s.Remove(ctx, "data/aa/p19"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadRange(ctx, "data/aa/p19", 0, 16); !errors.Is(err, ErrNotFound) {
		t.Fatalf("removed pack: %v", err)
	}
	// A pack saved again (a cut-off copy replaced) is read anew.
	if _, err := s.LoadRange(ctx, "data/aa/p18", 0, 16); err != nil {
		t.Fatal(err)
	}
	longer := append(append([]byte(nil), data...), []byte("tail")...)
	if err := s.Save(ctx, "data/aa/p18", longer); err != nil {
		t.Fatal(err)
	}
	if b, err := s.LoadRange(ctx, "data/aa/p18", -4, 4); err != nil || string(b) != "tail" {
		t.Fatalf("pack saved again read %q, %v", b, err)
	}
	s.closeHandles()
	if n := open(); n != 0 {
		t.Fatalf("%d handles open after closing", n)
	}
}
