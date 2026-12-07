package backend

import (
	"context"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"
)

// TestSFTPHandshakeDeadline: a server that accepts the connection and then
// says nothing does not stall the caller for good (0.71 S12).
func TestSFTPHandshakeDeadline(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	held := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			held <- c // keep it open, never answer
		}
	}()
	defer func() {
		select {
		case c := <-held:
			_ = c.Close()
		default:
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	u, _ := url.Parse("sftp://u@" + ln.Addr().String() + "/repo")
	done := make(chan error, 1)
	go func() {
		_, err := OpenSFTP(ctx, u, Options{SFTPPassword: "x"})
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "handshake") {
			t.Fatalf("got %v, want a handshake error", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the SSH handshake has no deadline")
	}
}
