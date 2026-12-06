package backend

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path"
	"strings"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// SFTP stores the repository on a remote host over SFTP.
type SFTP struct {
	conn    *ssh.Client
	client  *sftp.Client
	root    string
	loc     string
	handles handleCache // open pack handles for LoadRange (like SMB's)
	dirs    dirCache    // folders made already (Save)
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

	d := net.Dialer{Timeout: cfg.Timeout}
	nc, err := d.DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, fmt.Errorf("sftp: dial %s: %w", host, err)
	}
	c, chans, reqs, err := ssh.NewClientConn(nc, host, cfg)
	if err != nil {
		_ = nc.Close()
		return nil, fmt.Errorf("sftp: ssh handshake: %w", err)
	}
	conn := ssh.NewClient(c, chans, reqs)
	client, err := sftp.NewClient(conn,
		sftp.UseConcurrentWrites(true),
		sftp.MaxConcurrentRequestsPerFile(64))
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("sftp: start subsystem: %w", err)
	}

	root := u.Path
	if root == "" {
		root = "."
	}
	// sftp://host/~/repo means relative to the home directory.
	root = strings.TrimPrefix(root, "/~/")
	return &SFTP{
		conn:   conn,
		client: client,
		root:   root,
		loc:    fmt.Sprintf("sftp://%s@%s%s", user, host, u.Path),
	}, nil
}

func (s *SFTP) p(name string) string { return path.Join(s.root, name) }

// The handle cache behind the four entry points; SMB shares it.
func (s *SFTP) openFile(name string) (cachedFile, error) { return s.client.Open(s.p(name)) }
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

func (s *SFTP) Save(_ context.Context, name string, data []byte) error {
	data = padLock(name, data)
	p := s.p(name)
	dir := path.Dir(p)
	// A folder is asked for once, not before every file: on a distant server
	// that was a round trip per pack.
	mkdir := func() error {
		return s.dirs.ensure(dir, func(d string) error {
			if err := s.client.MkdirAll(d); err != nil {
				return fmt.Errorf("sftp mkdir %s: %w", d, err)
			}
			return nil
		})
	}
	if err := mkdir(); err != nil {
		return err
	}
	tmp := p + ".tmp-" + randSuffix()
	f, err := s.client.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY)
	if err != nil {
		// The folder may be gone although it was made before (a prune or
		// someone removed it): make it again and try once more.
		s.dirs.forget(dir)
		if merr := mkdir(); merr != nil {
			return merr
		}
		if f, err = s.client.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY); err != nil {
			return fmt.Errorf("sftp create %s: %w", tmp, err)
		}
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = s.client.Remove(tmp)
		return fmt.Errorf("sftp write %s: %w", tmp, err)
	}
	// Best effort: on the disk before the rename makes the file visible
	// (servers without the fsync extension skip it).
	_ = f.Sync()
	if err := f.Close(); err != nil {
		_ = s.client.Remove(tmp)
		return fmt.Errorf("sftp close %s: %w", tmp, err)
	}
	// A handle this backend keeps open would block the rename on servers
	// that refuse to move an open file (Windows SFTP servers do).
	s.forget(name)
	if err := s.client.PosixRename(tmp, p); err != nil {
		// Server without posix-rename: plain rename fails if target exists.
		if err2 := s.client.Rename(tmp, p); err2 != nil {
			if st, statErr := s.client.Stat(p); statErr == nil {
				if contentAddressed(name) && st.Size() == int64(len(data)) {
					// The name is the hash of the content: the existing
					// file holds the same data. One of another size is a
					// cut-off copy (a crash on a server without atomic
					// renames) and is replaced below.
					_ = s.client.Remove(tmp)
					return nil
				}
				// A lock being refreshed: the file must exist, complete, at
				// every moment. Removing it first left a gap in which another
				// host's prune saw no lock; so the new content goes over the
				// old one in place (see rewriteInPlace).
				if strings.HasPrefix(name, "locks/") && s.rewriteInPlace(p, data) == nil {
					_ = s.client.Remove(tmp)
					return nil
				}
				// Any other file that is rewritten: keeping the old one would
				// let it go stale, so it is replaced.
				if err3 := s.client.Remove(p); err3 == nil {
					if err2 = s.client.Rename(tmp, p); err2 == nil {
						return nil
					}
				}
			}
			_ = s.client.Remove(tmp)
			return fmt.Errorf("sftp rename %s: %w", p, err2)
		}
	}
	return nil
}

// lockFileSize is the size every lock file gets on SFTP: JSON padded with
// spaces, so a refresh in place never changes the size. A reader that took
// the size just before a refresh then still reads the whole file (a lock
// that grew by a character was read cut off, as no valid JSON, and counted
// as no lock).
const lockFileSize = 512

func padLock(name string, data []byte) []byte {
	if !strings.HasPrefix(name, "locks/") || len(data) >= lockFileSize {
		return data
	}
	return append(append(make([]byte, 0, lockFileSize), data...), strings.Repeat(" ", lockFileSize-len(data))...)
}

// rewriteInPlace writes data over the existing file p without ever making it
// shorter or removing it: JSON, as a lock file is, ends in spaces up to the
// old length when the new content is shorter. One write of a few hundred
// bytes is one request, so a reader sees the old or the new content whole.
func (s *SFTP) rewriteInPlace(p string, data []byte) error {
	f, err := s.client.OpenFile(p, os.O_WRONLY)
	if err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	buf := data
	if n := st.Size(); n > int64(len(data)) && n <= 1<<20 {
		buf = append(append(make([]byte, 0, n), data...), strings.Repeat(" ", int(n)-len(data))...)
	}
	if _, err := f.Write(buf); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// contentAddressed tells whether a repository file is named by the hash of
// its content (it never changes once written).
func contentAddressed(name string) bool {
	for _, d := range []string{"data/", "index/", "snapshots/", "keys/"} {
		if strings.HasPrefix(name, d) {
			return true
		}
	}
	return false
}

func (s *SFTP) Load(_ context.Context, name string) ([]byte, error) {
	f, err := s.client.Open(s.p(name))
	if err != nil {
		return nil, wrapNotFound(name, err)
	}
	defer f.Close()
	// Sized from the file and read with one ReadAt, which the client splits
	// into concurrent requests: io.ReadAll read in small, growing steps, one
	// round trip each (34 for a 16 MiB pack, 11 for an index file of 8 KiB).
	return readWhole(f, name, -1)
}

func (s *SFTP) LoadRange(_ context.Context, name string, offset int64, length int) ([]byte, error) {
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

func (s *SFTP) Size(_ context.Context, name string) (int64, error) {
	fi, err := s.client.Stat(s.p(name))
	if err != nil {
		return 0, wrapNotFound(name, err)
	}
	return fi.Size(), nil
}

// sftpListWorkers is how many folders List reads at once.
const sftpListWorkers = 8

func (s *SFTP) List(ctx context.Context, dir string) ([]string, error) {
	return walkListing(ctx, dir, sftpListWorkers, func(rel string) ([]walkEntry, bool, error) {
		entries, err := s.client.ReadDir(s.p(rel))
		if err != nil {
			if errors.Is(wrapNotFound(rel, err), ErrNotFound) {
				return nil, false, nil
			}
			return nil, false, err
		}
		out := make([]walkEntry, 0, len(entries))
		for _, e := range entries {
			if !e.IsDir() && isTempName(e.Name()) {
				continue
			}
			out = append(out, walkEntry{name: e.Name(), dir: e.IsDir()})
		}
		return out, true, nil
	})
}

func (s *SFTP) Remove(_ context.Context, name string) error {
	s.forget(name) // an open handle would keep the file
	return wrapNotFound(name, s.client.Remove(s.p(name)))
}

// RemoveDirs removes the empty folders below the repository and the
// repository folder (see DirRemover).
func (s *SFTP) RemoveDirs(_ context.Context) error {
	var walk func(rel string)
	walk = func(rel string) {
		entries, err := s.client.ReadDir(s.p(rel))
		if err != nil {
			return
		}
		for _, e := range entries {
			if e.IsDir() {
				walk(path.Join(rel, e.Name()))
			}
		}
		_ = s.client.RemoveDirectory(s.p(rel))
	}
	walk("")
	return nil
}

func (s *SFTP) Close() error {
	s.closeHandles()
	_ = s.client.Close()
	return s.conn.Close()
}
