package backend

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudsoda/go-smb2"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// sshServer is an SFTP server over SSH whose files (in memory) survive its
// connections.
type sshServer struct {
	t     *testing.T
	ln    net.Listener
	files sftp.Handlers

	mu     sync.Mutex
	key    ssh.Signer
	conns  map[net.Conn]bool
	logins int
	tries  int
	down   bool // connections are closed at once
}

func hostKey(t *testing.T) ssh.Signer {
	t.Helper()
	_, k, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// plainReader hides that the in-memory files can be told about the end of a
// connection: they would then fail for every later one too.
type plainReader struct{ sftp.FileReader }

func (p plainReader) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	f, err := p.FileReader.Fileread(r)
	if err != nil {
		return nil, err
	}
	return struct{ io.ReaderAt }{f}, nil
}

func newSSHServer(t *testing.T) *sshServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	files := sftp.InMemHandler()
	files.FileGet = plainReader{files.FileGet}
	srv := &sshServer{t: t, ln: ln, files: files, key: hostKey(t), conns: map[net.Conn]bool{}}
	t.Cleanup(func() { _ = ln.Close(); srv.drop() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go srv.serve(c)
		}
	}()
	return srv
}

func (s *sshServer) serve(c net.Conn) {
	defer c.Close()
	s.mu.Lock()
	s.tries++
	cfg := &ssh.ServerConfig{PasswordCallback: func(m ssh.ConnMetadata, p []byte) (*ssh.Permissions, error) {
		if m.User() != "u" || string(p) != "secret" {
			return nil, errors.New("no")
		}
		return nil, nil
	}}
	cfg.AddHostKey(s.key)
	down := s.down
	s.conns[c] = true
	s.mu.Unlock()
	if down {
		return
	}
	_, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		return
	}
	s.mu.Lock()
	s.logins++
	s.mu.Unlock()
	go ssh.DiscardRequests(reqs)
	for nch := range chans {
		ch, reqs, err := nch.Accept()
		if err != nil {
			return
		}
		go func() {
			for r := range reqs {
				_ = r.Reply(r.Type == "subsystem", nil)
			}
		}()
		go func() { _ = sftp.NewRequestServer(ch, s.files).Serve(); _ = ch.Close() }()
	}
}

// drop ends every connection.
func (s *sshServer) drop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for c := range s.conns {
		_ = c.Close()
		delete(s.conns, c)
	}
}

func (s *sshServer) set(f func()) { s.mu.Lock(); defer s.mu.Unlock(); f() }

func (s *sshServer) counts() (logins, tries int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.logins, s.tries
}

func (s *sshServer) open(t *testing.T) *SFTP {
	t.Helper()
	u, _ := url.Parse("sftp://u@" + s.ln.Addr().String() + "/repo")
	be, err := OpenSFTP(context.Background(), u, Options{SFTPPassword: "secret", SFTPHostKey: ssh.FingerprintSHA256(s.key.PublicKey())})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = be.Close() })
	return be
}

func quickPauses(t *testing.T, n int) {
	old := reconnectPauses
	reconnectPauses = make([]time.Duration, n)
	for i := 1; i < n; i++ {
		reconnectPauses[i] = 10 * time.Millisecond
	}
	t.Cleanup(func() { reconnectPauses = old })
}

// Reads go on after the connection was dropped, with one new connection for
// all of them.
func TestSFTPReadsSurviveDroppedConnection(t *testing.T) {
	quickPauses(t, 5)
	ctx := context.Background()
	srv := newSSHServer(t)
	s := srv.open(t)
	data := bytes.Repeat([]byte("0123456789abcdef"), 4096)
	for _, n := range []string{"data/aa/p1", "data/bb/p2", "index/i1", "config"} {
		if err := s.Save(ctx, n, data); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.LoadRange(ctx, "data/aa/p1", 0, 16); err != nil { // its handle stays open
		t.Fatal(err)
	}
	reads := map[string]func() error{
		"range": func() error {
			b, err := s.LoadRange(ctx, "data/aa/p1", 32, 64)
			if err == nil && !bytes.Equal(b, data[32:96]) {
				err = errors.New("wrong data")
			}
			return err
		},
		"end": func() error { _, err := s.LoadRange(ctx, "data/bb/p2", -16, 16); return err },
		"load": func() error {
			b, err := s.Load(ctx, "index/i1")
			if err == nil && !bytes.Equal(b, data) {
				err = fmt.Errorf("%d bytes", len(b))
			}
			return err
		},
		"loadmax": func() error { _, err := s.LoadMax(ctx, "config", 1<<20); return err },
		"size":    func() error { _, err := s.Size(ctx, "config"); return err },
		"list": func() error {
			n, err := s.List(ctx, "data")
			if err == nil && len(n) != 2 {
				err = fmt.Errorf("listed %q", n)
			}
			return err
		},
		"missing": func() error {
			if _, err := s.LoadRange(ctx, "data/cc/p3", 0, 1); !errors.Is(err, ErrNotFound) {
				return fmt.Errorf("a missing pack: %v", err)
			}
			return nil
		},
	}
	// Each kind of read as the first one after a drop.
	want := 1
	for name, read := range reads {
		srv.drop()
		if err := read(); err != nil {
			t.Errorf("%s after a drop: %v", name, err)
		}
		want++
		if n, _ := srv.counts(); n != want {
			t.Errorf("%s: %d logins, want %d", name, n, want)
			want = n
		}
	}
	// All at once, many readers.
	srv.drop()
	var wg sync.WaitGroup
	for range 5 {
		for name, read := range reads {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := read(); err != nil {
					t.Errorf("%s with others: %v", name, err)
				}
			}()
		}
	}
	wg.Wait()
	if n, _ := srv.counts(); n != want+1 {
		t.Errorf("%d logins for one drop, want 1", n-want)
	}
	// The end of a file is no lost connection.
	if _, err := s.LoadRange(ctx, "config", int64(len(data)), 5); err == nil {
		t.Error("read past the end")
	}
	if n, _ := srv.counts(); n != want+1 {
		t.Error("connected again for a short file")
	}
}

// Packs are stored again after a drop; other writes fail as before, are
// not repeated, and later ones have a connection.
func TestSFTPWritesAfterDroppedConnection(t *testing.T) {
	quickPauses(t, 5)
	ctx := context.Background()
	srv := newSSHServer(t)
	s := srv.open(t)
	srv.drop()
	if err := s.Save(ctx, "data/aa/p1", []byte("pack")); err != nil {
		t.Errorf("a pack: %v", err)
	}
	for _, n := range []string{"locks/l1", "snapshots/s1", "config"} {
		srv.drop()
		if err := s.Save(ctx, n, []byte("x")); err == nil {
			t.Errorf("%s was written after the connection was lost", n)
		}
		if _, err := s.Size(ctx, n); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: %v", n, err)
		}
		if err := s.Save(ctx, n, []byte("x")); err != nil {
			t.Errorf("%s on the new connection: %v", n, err)
		}
	}
}

// A server with another host key gets no login, and is not asked again.
func TestSFTPReconnectChecksHostKey(t *testing.T) {
	quickPauses(t, 5)
	ctx := context.Background()
	srv := newSSHServer(t)
	s := srv.open(t)
	if err := s.Save(ctx, "config", []byte("x")); err != nil {
		t.Fatal(err)
	}
	other := hostKey(t)
	srv.set(func() { srv.key = other })
	srv.drop()
	_, err := s.Load(ctx, "config")
	if !errors.Is(err, ErrConnectionLost) || !strings.Contains(err.Error(), "host key mismatch") {
		t.Errorf("another host key: %v", err)
	}
	if logins, tries := srv.counts(); logins != 1 || tries != 2 {
		t.Errorf("%d logins, %d connections, want 1 and 2", logins, tries)
	}
}

// A server that stays away: bounded attempts, shared by the readers; a
// cancelled run and Close end them; when the server is back reads work.
func TestSFTPServerStaysAway(t *testing.T) {
	quickPauses(t, 4)
	ctx := context.Background()
	srv := newSSHServer(t)
	s := srv.open(t)
	if err := s.Save(ctx, "config", []byte("x")); err != nil {
		t.Fatal(err)
	}
	srv.set(func() { srv.down = true })
	srv.drop()
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.Load(ctx, "config"); !errors.Is(err, ErrConnectionLost) {
				t.Errorf("server away: %v", err)
			}
		}()
	}
	wg.Wait()
	if _, tries := srv.counts(); tries > 1+2*4 {
		t.Errorf("%d connections for 8 waiting readers", tries-1)
	}
	reconnectPauses = []time.Duration{0, time.Hour}
	cctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	begin := time.Now()
	if _, err := s.Load(cctx, "config"); err == nil || time.Since(begin) > 10*time.Second {
		t.Errorf("cancelled: %v after %s", err, time.Since(begin))
	}
	srv.set(func() { srv.down = false })
	if b, err := s.Load(ctx, "config"); err != nil || string(b) != "x" {
		t.Errorf("server back: %q, %v", b, err)
	}
	srv.set(func() { srv.down = true })
	srv.drop()
	ended := make(chan error, 1)
	go func() { _, err := s.Load(ctx, "config"); ended <- err }()
	time.Sleep(200 * time.Millisecond)
	_ = s.Close()
	select {
	case err := <-ended:
		if err == nil {
			t.Error("read from a closed backend")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Close does not end the attempts")
	}
}

// deadFile is a file of a connection that ended.
type deadFile struct{ err error }

func (f deadFile) ReadAt([]byte, int64) (int, error) { return 0, f.err }
func (f deadFile) Stat() (fs.FileInfo, error)        { return nil, f.err }
func (f deadFile) Close() error                      { return f.err }

// SMB reads connect again too; an answer of the server is no lost
// connection.
func TestSMBReadsSurviveLostConnection(t *testing.T) {
	quickPauses(t, 5)
	ctx := context.Background()
	for name, c := range map[string]struct {
		err  error
		lost bool
	}{
		"transport":       {&smb2.TransportError{Err: errors.New("connection reset")}, true},
		"session deleted": {&smb2.ResponseError{Code: 0xC0000203}, true},
		"access denied":   {&smb2.ResponseError{Code: 0xC0000022}, false},
	} {
		t.Run(name, func(t *testing.T) {
			s, sh := newFakeSMB()
			sh.files["data/aa/p1"] = []byte("0123456789")
			live := s.openRO
			var mu sync.Mutex
			up, dials := true, 0
			s.openRO = func(n string) (cachedFile, error) {
				mu.Lock()
				defer mu.Unlock()
				if !up {
					return nil, c.err
				}
				return live(n)
			}
			s.redial.lost = smbLost
			s.redial.dial = func(context.Context) error {
				mu.Lock()
				defer mu.Unlock()
				if dials++; dials == 1 {
					return &net.OpError{Op: "dial", Err: errors.New("no route to host")}
				}
				up = true
				s.handles.reset()
				return nil
			}
			if _, err := s.LoadRange(ctx, "data/aa/p1", 0, 2); err != nil {
				t.Fatal(err)
			}
			// The connection ends: also the handle kept open fails.
			mu.Lock()
			up = false
			mu.Unlock()
			s.handles.mu.Lock()
			s.handles.open["data/aa/p1"].f = deadFile{c.err}
			s.handles.mu.Unlock()
			var wg sync.WaitGroup
			for range 6 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					b, err := s.LoadRange(ctx, "data/aa/p1", 2, 3)
					if c.lost && (err != nil || string(b) != "234") {
						t.Errorf("read %q, %v", b, err)
					}
					if !c.lost && !errors.Is(err, c.err) {
						t.Errorf("read %q, %v, want the server's answer", b, err)
					}
				}()
			}
			wg.Wait()
			if want := map[bool]int{true: 2, false: 0}[c.lost]; dials != want {
				t.Errorf("%d attempts to connect, want %d", dials, want)
			}
		})
	}
}

// smbProxy forwards to a real server until it is dropped.
func smbProxy(t *testing.T, to string) (addr string, drop func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			b, err := net.Dial("tcp", to)
			if err != nil {
				_ = c.Close()
				continue
			}
			mu.Lock()
			conns = append(conns, c, b)
			mu.Unlock()
			go func() { _, _ = c.(*net.TCPConn).ReadFrom(b); _ = c.Close() }()
			go func() { _, _ = b.(*net.TCPConn).ReadFrom(c); _ = b.Close() }()
		}
	}()
	return ln.Addr().String(), func() {
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
		conns = nil
	}
}

// The same with a real server (BACKUPZIT_TEST_SMB_URL).
func TestSMBRealServerDropped(t *testing.T) {
	quickPauses(t, 5)
	ctx := context.Background()
	be, u, opts := testSMB(t)
	host := u.Host
	if u.Port() == "" {
		host = net.JoinHostPort(u.Hostname(), "445")
	}
	addr, drop := smbProxy(t, host)
	via := *u
	via.Host = addr
	s, err := OpenSMB(ctx, &via, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := be.Save(ctx, "data/aa/p1", []byte("0123456789")); err != nil {
		t.Fatal(err)
	}
	for name, read := range map[string]func() error{
		"range": func() error { _, err := s.LoadRange(ctx, "data/aa/p1", 1, 4); return err },
		"load":  func() error { _, err := s.Load(ctx, "data/aa/p1"); return err },
		"size":  func() error { _, err := s.Size(ctx, "data/aa/p1"); return err },
		"list":  func() error { _, err := s.List(ctx, "data"); return err },
		"pack":  func() error { return s.Save(ctx, "data/bb/p2", []byte("x")) },
	} {
		if err := read(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		drop()
		if err := read(); err != nil {
			t.Errorf("%s after a drop: %v", name, err)
		}
	}
}
