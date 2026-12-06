// Package testutil provides helpers for tests, such as an in-process SFTP server.
package testutil

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// SFTPServer is an in-memory SFTP server listening on localhost.
type SFTPServer struct {
	Addr        string
	User        string
	Password    string
	Fingerprint string

	ln       net.Listener
	handlers sftp.Handlers
	wg       sync.WaitGroup
	latency  atomic.Int64 // nanoseconds every answer of the server is delayed
	legacy   atomic.Bool  // no posix-rename: a rename onto an existing file fails
}

// SetLegacyRename makes the server behave like one without the
// posix-rename extension (old embedded and NAS servers): renaming onto an
// existing file fails with "file exists". Sessions made afterwards use it.
func (s *SFTPServer) SetLegacyRename(on bool) { s.legacy.Store(on) }

// legacyCmd hides PosixRename of the wrapped handler, so the request server
// treats it as the plain rename of SFTP version 3.
type legacyCmd struct{ sftp.FileCmder }

// SetLatency delays everything the server sends by d (in order, without
// limiting the bandwidth), so one request and its answer cost a round trip
// of d. Connections made afterwards use it (benchmarks of the request count).
func (s *SFTPServer) SetLatency(d time.Duration) { s.latency.Store(int64(d)) }

// delayConn sends what is written after a delay, keeping the order.
type delayConn struct {
	net.Conn
	d    time.Duration
	q    chan delayed
	done chan struct{}
	once sync.Once
}

type delayed struct {
	at time.Time
	b  []byte
}

func newDelayConn(c net.Conn, d time.Duration) *delayConn {
	dc := &delayConn{Conn: c, d: d, q: make(chan delayed, 4096), done: make(chan struct{})}
	go func() {
		for {
			select {
			case m := <-dc.q:
				time.Sleep(time.Until(m.at))
				if _, err := c.Write(m.b); err != nil {
					return
				}
			case <-dc.done:
				return
			}
		}
	}()
	return dc
}

func (c *delayConn) Write(b []byte) (int, error) {
	cp := append([]byte(nil), b...)
	select {
	case c.q <- delayed{at: time.Now().Add(c.d), b: cp}:
		return len(b), nil
	case <-c.done:
		return 0, net.ErrClosed
	}
}

func (c *delayConn) Close() error {
	c.once.Do(func() { close(c.done) })
	return c.Conn.Close()
}

// StartSFTPServer starts a server with an in-memory filesystem.
func StartSFTPServer(user, password string) (*SFTPServer, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		return nil, err
	}
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
			if c.User() == user && string(pw) == password {
				return nil, nil
			}
			return nil, errors.New("access denied")
		},
	}
	// Like a stock OpenSSH install, also offer an ECDSA host key. Clients
	// must still pick ed25519, whose fingerprint operators pin.
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	ecSigner, err := ssh.NewSignerFromKey(ecKey)
	if err != nil {
		return nil, err
	}
	cfg.AddHostKey(ecSigner)
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s := &SFTPServer{
		Addr:        ln.Addr().String(),
		User:        user,
		Password:    password,
		Fingerprint: ssh.FingerprintSHA256(signer.PublicKey()),
		ln:          ln,
		handlers:    sftp.InMemHandler(),
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			if d := time.Duration(s.latency.Load()); d > 0 {
				nc = newDelayConn(nc, d)
			}
			go s.serve(nc, cfg)
		}
	}()
	return s, nil
}

// URL returns sftp://user@addr/path.
func (s *SFTPServer) URL(path string) string {
	return fmt.Sprintf("sftp://%s@%s/%s", s.User, s.Addr, path)
}

func (s *SFTPServer) serve(nc net.Conn, cfg *ssh.ServerConfig) {
	_, chans, reqs, err := ssh.NewServerConn(nc, cfg)
	if err != nil {
		_ = nc.Close()
		return
	}
	go ssh.DiscardRequests(reqs)
	for nch := range chans {
		if nch.ChannelType() != "session" {
			_ = nch.Reject(ssh.UnknownChannelType, "unsupported")
			continue
		}
		ch, chReqs, err := nch.Accept()
		if err != nil {
			continue
		}
		go func() {
			for req := range chReqs {
				ok := req.Type == "subsystem" && len(req.Payload) > 4 && string(req.Payload[4:]) == "sftp"
				_ = req.Reply(ok, nil)
				if ok {
					h := s.handlers
					if s.legacy.Load() {
						h.FileCmd = legacyCmd{h.FileCmd}
					}
					srv := sftp.NewRequestServer(ch, h)
					if err := srv.Serve(); err != nil && err != io.EOF {
						_ = err
					}
					_ = srv.Close()
					_ = ch.Close()
				}
			}
		}()
	}
}

// Close stops accepting connections.
func (s *SFTPServer) Close() error {
	err := s.ln.Close()
	s.wg.Wait()
	return err
}
