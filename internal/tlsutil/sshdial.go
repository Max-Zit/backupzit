package tlsutil

import (
	"context"
	"net"
	"time"

	"golang.org/x/crypto/ssh"
)

// DialSSH is ssh.Dial whose cfg.Timeout covers the handshake and the sign-in
// too, not only the TCP connection: a machine that accepts the connection and
// then says nothing would hold the caller for good. The connection is closed
// when ctx ends.
func DialSSH(ctx context.Context, addr string, cfg *ssh.ClientConfig) (*ssh.Client, error) {
	limit := cfg.Timeout
	if limit <= 0 {
		limit = 20 * time.Second
	}
	d := net.Dialer{Timeout: limit}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(2 * limit)) // the sign-in may ask several times
	c, chans, reqs, err := ssh.NewClientConn(conn, addr, cfg)
	if err != nil {
		stop()
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return ssh.NewClient(c, chans, reqs), nil
}
