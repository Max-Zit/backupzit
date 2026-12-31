package backend

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// SFTP stores the repository on a remote host over SFTP.
type SFTP struct {
	link    sync.RWMutex // guards conn, client and dead
	conn    *ssh.Client
	client  *sftp.Client
	dead    chan struct{} // closed when the connection of client ended
	root    string
	loc     string
	handles handleCache // open pack handles for LoadRange (like SMB's)
	redial  reconnector
}

// cl is the client of the connection in use.
func (s *SFTP) cl() *sftp.Client {
	s.link.RLock()
	defer s.link.RUnlock()
	return s.client
}

// use puts a new connection in place of the one before, which is closed.
func (s *SFTP) use(conn *ssh.Client, client *sftp.Client) {
	dead := make(chan struct{})
	go func() { _ = client.Wait(); close(dead) }()
	s.link.Lock()
	oldConn, oldClient := s.conn, s.client
	s.conn, s.client, s.dead = conn, client, dead
	s.link.Unlock()
	if oldConn != nil {
		_ = oldConn.Close() // first: closing handles must not wait for it
	}
	if oldClient != nil {
		_ = oldClient.Close()
		s.handles.reset()
	}
}

// lostConn tells whether err came from the end of the connection. The
// client reports some as a plain EOF, which the end of a file is too: then
// the connection itself is asked, which notices a moment later.
func (s *SFTP) lostConn(err error) bool {
	if errors.Is(err, sftp.ErrSSHFxConnectionLost) || connDropped(err) || errors.Is(err, net.ErrClosed) {
		return true
	}
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrTooLarge) {
		return false
	}
	s.link.RLock()
	dead := s.dead
	s.link.RUnlock()
	select {
	case <-dead:
		return true
	case <-time.After(100 * time.Millisecond):
		return false
	}
}

// ErrHostKeyUnknown is returned when no host key fingerprint was pinned.
// The error message contains the fingerprint presented by the server so the
// operator can verify and pin it.
type ErrHostKeyUnknown struct{ Fingerprint, KeyType string }

func (e *ErrHostKeyUnknown) Error() string {
	return fmt.Sprintf("sftp: server host key not pinned; server presented %s key %s (verify it and pass it as the host key fingerprint)", e.KeyType, e.Fingerprint)
}

// OpenSFTP connects to sftp://user@host[:port]/path.
func OpenSFTP(ctx context.Context, u *url.URL, opts Options) (*SFTP, error) {
	user := u.User.Username()
	if user == "" {
		return nil, errors.New("sftp: username missing in url")
	}
	host := u.Host
	if u.Port() == "" {
		host = net.JoinHostPort(u.Hostname(), "22")
	}

	var auths []ssh.AuthMethod
	if opts.SFTPKeyFile != "" {
		key, err := os.ReadFile(opts.SFTPKeyFile)
		if err != nil {
			return nil, fmt.Errorf("sftp: read key: %w", err)
		}
		signer, err := ssh.ParsePrivateKey(key)
		if err != nil {
			return nil, fmt.Errorf("sftp: parse key: %w", err)
		}
		auths = append(auths, ssh.PublicKeys(signer))
	}
	if pw, ok := u.User.Password(); ok && opts.SFTPPassword == "" {
		opts.SFTPPassword = pw
	}
	if opts.SFTPPassword != "" {
		pw := opts.SFTPPassword
		auths = append(auths, ssh.Password(pw),
			ssh.KeyboardInteractive(func(_, _ string, qs []string, _ []bool) ([]string, error) {
				ans := make([]string, len(qs))
				for i := range ans {
					ans[i] = pw
				}
				return ans, nil
			}))
	}
	if len(auths) == 0 {
		return nil, errors.New("sftp: no password or key provided")
	}

	cfg := &ssh.ClientConfig{
		User:    user,
		Auth:    auths,
		Timeout: 30 * time.Second,
		// Prefer ed25519 so the pinned fingerprint matches what operators
		// get from "ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub".
		HostKeyAlgorithms: []string{
			ssh.KeyAlgoED25519,
			ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521,
			ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256,
		},
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			fp := ssh.FingerprintSHA256(key)
			if opts.SFTPInsecure {
				return nil
			}
			if opts.SFTPHostKey == "" {
				return &ErrHostKeyUnknown{Fingerprint: fp, KeyType: key.Type()}
			}
			// Several fingerprints may be pinned, separated by commas.
			for _, want := range strings.Split(opts.SFTPHostKey, ",") {
				if strings.TrimSpace(want) == fp {
					return nil
				}
			}
			return fmt.Errorf("sftp: host key mismatch: expected %s, server presented %s key %s", opts.SFTPHostKey, key.Type(), fp)
		},
	}

	root := u.Path
	if root == "" {
		root = "."
	}
	// sftp://host/~/repo means relative to the home directory.
	root = strings.TrimPrefix(root, "/~/")
	s := &SFTP{root: root, loc: fmt.Sprintf("sftp://%s@%s%s", user, host, u.Path)}
	// Every connection is made with the same cfg: account, credentials and
	// the check of the host key.
	s.redial.loc, s.redial.lost = s.loc, s.lostConn
	s.redial.dial = func(ctx context.Context) error {
		conn, client, err := dialSFTP(ctx, host, cfg)
		if err != nil {
			return err
		}
		s.use(conn, client)
		return nil
	}
	if err := s.redial.dial(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// dialSFTP connects to host and starts the SFTP subsystem.
func dialSFTP(ctx context.Context, host string, cfg *ssh.ClientConfig) (*ssh.Client, *sftp.Client, error) {
	d := net.Dialer{Timeout: cfg.Timeout, Control: giveUpOnSilence}
	nc, err := d.DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, nil, fmt.Errorf("sftp: dial %s: %w", host, err)
	}
	// A cancelled run does not wait for a server that says nothing.
	defer context.AfterFunc(ctx, func() { _ = nc.SetDeadline(time.Now()) })()
	// The SSH handshake and the start of the SFTP subsystem have a deadline
	// too: a server that accepts the connection and then says nothing
	// stalled the caller for good (0.71 S12).
	deadline := time.Now().Add(cfg.Timeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = nc.SetDeadline(deadline)
	c, chans, reqs, err := ssh.NewClientConn(nc, host, cfg)
	if err != nil {
		_ = nc.Close()
		return nil, nil, fmt.Errorf("sftp: ssh handshake: %w", err)
	}
	conn := ssh.NewClient(c, chans, reqs)
	client, err := sftp.NewClient(conn,
		sftp.UseConcurrentWrites(true),
		sftp.MaxConcurrentRequestsPerFile(64))
	if err != nil {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("sftp: start subsystem: %w", err)
	}
	_ = nc.SetDeadline(time.Time{})
	return conn, client, nil
}

func (s *SFTP) p(name string) string { return path.Join(s.root, name) }

// The handle cache behind the four entry points; SMB shares it.
func (s *SFTP) openFile(name string) (cachedFile, error) { return s.cl().Open(s.p(name)) }
func (s *SFTP) acquire(name string) (*cachedHandle, error) {
	return s.handles.acquire(name, s.openFile)
}
func (s *SFTP) release(h *cachedHandle) { s.handles.release(h) }
func (s *SFTP) forget(name string)      { s.handles.forget(name) }
func (s *SFTP) closeHandles()           { s.handles.closeHandles() }

func (s *SFTP) Location() string { return s.loc }

func wrapNotFound(name string, err error) error {
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%s: %w", name, ErrNotFound)
	}
	var se *sftp.StatusError
	if errors.As(err, &se) && se.FxCode() == sftp.ErrSSHFxNoSuchFile {
		return fmt.Errorf("%s: %w", name, ErrNotFound)
	}
	return err
}

func (s *SFTP) Save(ctx context.Context, name string, data []byte) error {
	if !strings.HasPrefix(name, "data/") {
		return s.redial.single(func() error { return s.saveOnce(name, data) })
	}
	return s.redial.do(ctx, func() error { return s.saveOnce(name, data) })
}

func (s *SFTP) saveOnce(name string, data []byte) error {
	client := s.cl() // one connection for the whole save
	p := s.p(name)
	if err := client.MkdirAll(path.Dir(p)); err != nil {
		return fmt.Errorf("sftp mkdir %s: %w", path.Dir(p), err)
	}
	tmp := p + ".tmp-" + randSuffix()
	f, err := client.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY)
	if err != nil {
		return fmt.Errorf("sftp create %s: %w", tmp, err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = client.Remove(tmp)
		return fmt.Errorf("sftp write %s: %w", tmp, err)
	}
	// On the disk before the rename makes the file visible. Servers without
	// the fsync extension skip it; one that has it and reports a failure (a
	// disk error, a full quota) has not stored the data.
	if err := f.Sync(); err != nil && syncFailed(client, err) {
		_ = f.Close()
		_ = client.Remove(tmp)
		return fmt.Errorf("sftp fsync %s: %w", tmp, err)
	}
	if err := f.Close(); err != nil {
		_ = client.Remove(tmp)
		return fmt.Errorf("sftp close %s: %w", tmp, err)
	}
	// A handle this backend keeps open would block the rename on servers
	// that refuse to move an open file (Windows SFTP servers do).
	s.forget(name)
	if err := sftpPosixRename(client, tmp, p); err != nil {
		// Server without posix-rename: plain rename fails if target exists.
		if err2 := sftpRename(client, tmp, p); err2 != nil {
			if st, statErr := client.Stat(p); statErr == nil {
				if strings.HasPrefix(name, "locks/") {
					_ = client.Remove(tmp)
					return overwriteInPlace(client, p, st.Size(), data)
				}
				if contentAddressed(name) && st.Size() == int64(len(data)) && sftpHolds(client, p, data) {
					// The name is the hash of the content and the file still
					// holds it. A cut-off copy (a crash on a server without
					// atomic renames) or one damaged on the disk, which a
					// repair wants stored again, is replaced below.
					_ = client.Remove(tmp)
					return nil
				}
				if err3 := client.Remove(p); err3 == nil {
					if err2 = sftpRename(client, tmp, p); err2 == nil {
						return nil
					}
				}
			}
			_ = client.Remove(tmp)
			return fmt.Errorf("sftp rename %s: %w", p, err2)
		}
	}
	return nil
}

// How files get their final name (tests stand in for servers without
// posix-rename).
var (
	sftpPosixRename = func(c *sftp.Client, from, to string) error { return c.PosixRename(from, to) }
	sftpRename      = func(c *sftp.Client, from, to string) error { return c.Rename(from, to) }
)

// overwriteInPlace refreshes a lock file of size bytes on a server that cannot
// replace a file. Deleting it first would leave a moment without a lock, and
// with the connection cut there much longer: another client could prune what a
// running backup has stored. The new content goes over the old one in a single
// write, never shorter than it (JSON ends with any number of spaces), so the
// file is whole at every moment.
func overwriteInPlace(client *sftp.Client, p string, size int64, data []byte) error {
	if n := int(min(size, 32<<10)) - len(data); n > 0 {
		data = append(slices.Clip(data), bytes.Repeat([]byte(" "), n)...)
	}
	f, err := client.OpenFile(p, os.O_WRONLY)
	if err != nil {
		return fmt.Errorf("sftp open %s: %w", p, err)
	}
	if _, err := f.WriteAt(data, 0); err != nil {
		_ = f.Close()
		return fmt.Errorf("sftp write %s: %w", p, err)
	}
	return f.Close()
}

// contentAddressed tells whether a repository file is named by the hash of
// its content (it never changes once written).
// syncFailed tells a real failure of fsync from a server or file system that
// has none.
func syncFailed(c *sftp.Client, err error) bool {
	if _, ok := c.HasExtension("fsync@openssh.com"); !ok {
		return false
	}
	var st *sftp.StatusError
	return errors.As(err, &st) && st.FxCode() == sftp.ErrSSHFxFailure
}

// sftpHolds tells whether the file p holds data.
func sftpHolds(c *sftp.Client, p string, data []byte) bool {
	f, err := c.Open(p)
	if err != nil {
		return false
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, int64(len(data))+1))
	return err == nil && bytes.Equal(b, data)
}

func contentAddressed(name string) bool {
	for _, d := range []string{"data/", "index/", "snapshots/", "keys/", "recover/"} {
		if strings.HasPrefix(name, d) {
			return true
		}
	}
	return false
}

func (s *SFTP) Load(ctx context.Context, name string) (b []byte, err error) {
	err = s.redial.do(ctx, func() (err error) { b, err = s.loadOnce(name); return err })
	return b, err
}

func (s *SFTP) loadOnce(name string) ([]byte, error) {
	f, err := s.cl().Open(s.p(name))
	if err != nil {
		return nil, wrapNotFound(name, err)
	}
	defer f.Close()
	return io.ReadAll(f)
}

func (s *SFTP) LoadRange(ctx context.Context, name string, offset int64, length int) (b []byte, err error) {
	err = s.redial.do(ctx, func() (err error) { b, err = s.loadRangeOnce(name, offset, length); return err })
	return b, err
}

func (s *SFTP) loadRangeOnce(name string, offset int64, length int) ([]byte, error) {
	h, err := s.acquire(name)
	if err != nil {
		return nil, wrapNotFound(name, err)
	}
	defer s.release(h)
	f := h.f
	if offset < 0 {
		fi, err := f.Stat()
		if err != nil {
			s.forget(name)
			return nil, err
		}
		offset = fi.Size() + offset
	}
	buf := make([]byte, length)
	n, err := f.ReadAt(buf, offset)
	if n == length {
		return buf, nil
	}
	if err == nil {
		err = io.ErrUnexpectedEOF
	}
	s.forget(name) // the file may have changed or gone: open it again next time
	return nil, fmt.Errorf("read %s@%d+%d: %w", name, offset, length, err)
}

func (s *SFTP) Size(ctx context.Context, name string) (int64, error) {
	fi, err := s.stat(ctx, name)
	if err != nil {
		return 0, err
	}
	return fi.Size(), nil
}

func (s *SFTP) stat(ctx context.Context, name string) (fi fs.FileInfo, err error) {
	err = s.redial.do(ctx, func() (err error) {
		fi, err = s.cl().Stat(s.p(name))
		return wrapNotFound(name, err)
	})
	return fi, err
}

func (s *SFTP) List(ctx context.Context, dir string) (out []string, err error) {
	err = s.redial.do(ctx, func() (err error) { out, err = s.listOnce(dir); return err })
	return out, err
}

func (s *SFTP) listOnce(dir string) ([]string, error) {
	var out []string
	var walk func(rel string) error
	walk = func(rel string) error {
		entries, err := s.cl().ReadDir(s.p(rel))
		if err != nil {
			if errors.Is(wrapNotFound(rel, err), ErrNotFound) {
				return nil
			}
			return err
		}
		for _, e := range entries {
			if !validEntry(e.Name()) {
				continue // neither walked nor listed (S6)
			}
			child := path.Join(rel, e.Name())
			if e.IsDir() {
				if err := walk(child); err != nil {
					return err
				}
				continue
			}
			if isTempName(e.Name()) {
				continue
			}
			out = append(out, child)
		}
		return nil
	}
	err := walk(dir)
	return validNames(out), err
}

func (s *SFTP) Remove(_ context.Context, name string) error {
	s.forget(name) // an open handle would keep the file
	return wrapNotFound(name, s.cl().Remove(s.p(name)))
}

// RemoveDirs removes the empty folders below the repository and the
// repository folder (see DirRemover).
func (s *SFTP) RemoveDirs(_ context.Context) error {
	var walk func(rel string)
	walk = func(rel string) {
		entries, err := s.cl().ReadDir(s.p(rel))
		if err != nil {
			return
		}
		for _, e := range entries {
			if e.IsDir() {
				walk(path.Join(rel, e.Name()))
			}
		}
		_ = s.cl().RemoveDirectory(s.p(rel))
	}
	walk("")
	return nil
}

func (s *SFTP) Close() error {
	s.redial.shut()
	s.redial.turn <- struct{}{} // an attempt to connect ends first
	defer func() { <-s.redial.turn }()
	s.closeHandles()
	_ = s.client.Close()
	return s.conn.Close()
}
