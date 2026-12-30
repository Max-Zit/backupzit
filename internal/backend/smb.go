package backend

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudsoda/go-smb2"
)

// SMB stores the repository on a Windows/Samba share using SMB2/3 with
// explicit credentials, so it also works from services running as
// LocalSystem and from Linux agents.
//
// Location: smb://[domain;]user@host[:port]/share[/path]
type SMB struct {
	link    sync.RWMutex // guards conn, session and share
	redial  reconnector
	conn    net.Conn
	session *smb2.Session
	share   *smb2.Share
	root    string
	loc     string

	unsigned atomic.Bool // the connection in use is not signed (smbsign.go)

	dirs    dirCache                              // folders made already (Save)
	handles handleCache                           // open handles of packs read recently (smbread.go)
	openRO  func(name string) (cachedFile, error) // tests; nil: open on the share

	// closeOnce: Close runs once. A repository closes its backend, and code
	// that opened the backend itself often closes it again; a second
	// unmount of the share waits for an answer that never comes, which
	// hung every console backup after the first one (#156).
	closeOnce sync.Once
	closeErr  error
	closeFn   func() error // tests; nil: unmount, log off, close the connection
}

// OpenSMB connects and mounts the share named in u.
func OpenSMB(ctx context.Context, u *url.URL, opts Options) (*SMB, error) {
	user := u.User.Username()
	if pw, ok := u.User.Password(); ok && opts.SMBPassword == "" {
		opts.SMBPassword = pw
	}
	domain := opts.SMBDomain
	if d, n, ok := strings.Cut(user, ";"); ok {
		domain, user = d, n
	}
	if user == "" {
		return nil, errors.New("smb: username missing in location (smb://user@host/share/path)")
	}
	parts := strings.SplitN(strings.Trim(u.Path, "/"), "/", 2)
	if parts[0] == "" {
		return nil, errors.New("smb: share missing in location (smb://user@host/share/path)")
	}
	shareName, root := parts[0], ""
	if len(parts) == 2 {
		root = strings.Trim(parts[1], "/")
	}
	host := u.Host
	if u.Port() == "" {
		host = net.JoinHostPort(u.Hostname(), "445")
	}
	s := &SMB{root: root, loc: fmt.Sprintf(`smb://%s@%s/%s/%s`, user, host, shareName, root)}
	s.redial.loc, s.redial.lost = s.loc, smbLost
	account := strings.ToLower(host + "|" + domain + ";" + user)
	// Every connection is made the same way: server, account and share.
	var connect func(ctx context.Context, sign bool) error
	connect = func(ctx context.Context, sign bool) error {
		d := net.Dialer{Timeout: 30 * time.Second, Control: giveUpOnSilence}
		conn, err := d.DialContext(ctx, "tcp", host)
		if err != nil {
			return fmt.Errorf("smb: connect %s: %w", host, err)
		}
		watch := &loginWatch{Conn: conn}
		dialer := &smb2.Dialer{Negotiator: smb2.Negotiator{RequireMessageSigning: sign}, Initiator: &smb2.NTLMInitiator{User: user, Password: opts.SMBPassword, Domain: domain}}
		session, err := dialer.DialConn(ctx, watch, u.Hostname())
		guest := watch.end()
		if guest && smbSignedBefore(account) {
			_ = conn.Close()
			return smbUnsignedRefusal(user)
		}
		if err != nil {
			_ = conn.Close()
			if sign && guest { // refused by the library only because of the signature
				return connect(ctx, false)
			}
			return fmt.Errorf("smb: login as %s: %w", user, err)
		}
		share, err := session.WithContext(ctx).Mount(fmt.Sprintf(`\\%s\%s`, u.Hostname(), shareName))
		if err != nil {
			if smbVerifyFailed(err) && sign {
				_ = conn.Close() // no log off: its answer has no signature either
				if smbSignedBefore(account) {
					return smbUnsignedRefusal(user)
				}
				return connect(ctx, false)
			}
			_ = session.Logoff()
			_ = conn.Close()
			return fmt.Errorf("smb: open share %q: %w", shareName, err)
		}
		if sign && !guest {
			noteSMBSigned(account)
			s.unsigned.Store(false)
		} else if !s.unsigned.Swap(true) {
			slog.Warn("the SMB server does not sign the connection (it logs the account in as a guest, or cannot sign): somebody on the network between could change or delete the backups; use an account that exists on the server", "location", s.loc)
		}
		s.use(conn, session, share.WithContext(context.Background()))
		return nil
	}
	s.redial.dial = func(ctx context.Context) error { return connect(ctx, true) }
	if err := s.redial.dial(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// sh is the share of the connection in use.
func (s *SMB) sh() *smb2.Share {
	s.link.RLock()
	defer s.link.RUnlock()
	return s.share
}

// use puts a new connection in place of the one before, which is closed.
func (s *SMB) use(conn net.Conn, session *smb2.Session, share *smb2.Share) {
	s.link.Lock()
	old := s.conn
	s.conn, s.session, s.share = conn, session, share
	s.link.Unlock()
	if old != nil {
		_ = old.Close() // first: closing handles must not wait for it
		s.handles.reset()
	}
}

// smbLost tells whether err means that the connection, or the session on
// it, is gone.
func smbLost(err error) bool {
	var te *smb2.TransportError
	var ie *smb2.InvalidResponseError // the client ends the connection then
	if errors.As(err, &te) || errors.As(err, &ie) || connDropped(err) || errors.Is(err, net.ErrClosed) {
		return true
	}
	var re *smb2.ResponseError
	if errors.As(err, &re) {
		switch re.Code {
		case 0xC00000C9, // STATUS_NETWORK_NAME_DELETED
			0xC0000203, // STATUS_USER_SESSION_DELETED
			0xC000035C: // STATUS_NETWORK_SESSION_EXPIRED
			return true
		}
	}
	return false
}

// p converts a repository name to a share path with backslashes.
func (s *SMB) p(name string) string {
	return strings.ReplaceAll(path.Join(s.root, name), "/", `\`)
}

func (s *SMB) Location() string { return s.loc }

func smbNotFound(name string, err error) error {
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%s: %w", name, ErrNotFound)
	}
	return err
}

func (s *SMB) Save(ctx context.Context, name string, data []byte) error {
	if !strings.HasPrefix(name, "data/") {
		return s.redial.single(func() error { return s.saveOnce(name, data) })
	}
	return s.redial.do(ctx, func() error { return s.saveOnce(name, data) })
}

func (s *SMB) saveOnce(name string, data []byte) error {
	share := s.sh() // one connection for the whole save
	p := s.p(name)
	dir := strings.ReplaceAll(path.Dir(path.Join(s.root, name)), "/", `\`)
	mkdir := func() error {
		return s.dirs.ensure(dir, func(d string) error {
			if err := share.MkdirAll(d, 0o755); err != nil {
				return fmt.Errorf("smb mkdir %s: %w", d, err)
			}
			return nil
		})
	}
	if err := mkdir(); err != nil {
		return err
	}
	tmp := p + ".tmp-" + randSuffix()
	f, err := share.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, fs.ErrNotExist) {
		// The folder is gone (removed by a prune or by hand) although it was
		// made before: make it again and retry once.
		s.dirs.forget(dir)
		if err = mkdir(); err != nil {
			return err
		}
		f, err = share.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	}
	if err != nil {
		return fmt.Errorf("smb create %s: %w", tmp, err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = share.Remove(tmp)
		return fmt.Errorf("smb write %s: %w", tmp, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = share.Remove(tmp)
		return fmt.Errorf("smb flush %s: %w", tmp, err)
	}
	if err := f.Close(); err != nil {
		_ = share.Remove(tmp)
		return err
	}
	// Rename uses SMB ReplaceIfExists: readers see the old or new complete
	// object. Never delete the destination first (locks must stay visible).
	// A handle this backend keeps open would block the rename.
	s.forget(name)
	if err := share.Rename(tmp, p); err != nil {
		_ = share.Remove(tmp)
		return fmt.Errorf("smb rename %s: %w", p, err)
	}
	return nil
}

func (s *SMB) Load(ctx context.Context, name string) (b []byte, err error) {
	err = s.redial.do(ctx, func() (err error) { b, err = s.loadOnce(name); return err })
	return b, err
}

func (s *SMB) loadOnce(name string) ([]byte, error) {
	f, err := s.openFile(name)
	if err != nil {
		return nil, smbNotFound(name, err)
	}
	defer f.Close()
	return readWhole(f, name, -1)
}

func (s *SMB) LoadRange(ctx context.Context, name string, offset int64, length int) (b []byte, err error) {
	err = s.redial.do(ctx, func() (err error) { b, err = s.loadRangeOnce(name, offset, length); return err })
	return b, err
}

func (s *SMB) loadRangeOnce(name string, offset int64, length int) ([]byte, error) {
	h, err := s.acquire(name)
	if err != nil {
		return nil, smbNotFound(name, err)
	}
	defer s.release(h)
	f := h.f
	if offset < 0 {
		fi, err := f.Stat()
		if err != nil {
			s.forget(name)
			return nil, err
		}
		offset += fi.Size()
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

func (s *SMB) Size(ctx context.Context, name string) (int64, error) {
	fi, err := s.stat(ctx, name)
	if err != nil {
		return 0, err
	}
	return fi.Size(), nil
}

func (s *SMB) stat(ctx context.Context, name string) (fi fs.FileInfo, err error) {
	err = s.redial.do(ctx, func() (err error) {
		fi, err = s.sh().Stat(s.p(name))
		return smbNotFound(name, err)
	})
	return fi, err
}

func (s *SMB) List(ctx context.Context, dir string) (out []string, err error) {
	err = s.redial.do(ctx, func() (err error) { out, err = s.listOnce(dir); return err })
	return out, err
}

func (s *SMB) listOnce(dir string) (out []string, err error) {
	// Fail malformed directory listings instead of letting an unexpected
	// panic in the SMB client crash the agent.
	defer func() {
		if p := recover(); p != nil {
			out, err = nil, fmt.Errorf("smb: invalid directory listing from server: %v", p)
		}
	}()
	var walk func(rel string) error
	walk = func(rel string) error {
		entries, err := s.sh().ReadDir(s.p(rel))
		if err != nil {
			if errors.Is(smbNotFound(rel, err), ErrNotFound) {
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
			if !isTempName(e.Name()) {
				out = append(out, child)
			}
		}
		return nil
	}
	err = walk(dir)
	return validNames(out), err
}

func (s *SMB) Remove(_ context.Context, name string) error {
	s.forget(name) // an open handle would keep the file
	return smbNotFound(name, s.sh().Remove(s.p(name)))
}

// RemoveDirs removes the empty folders below the repository and the
// repository folder (see DirRemover).
func (s *SMB) RemoveDirs(_ context.Context) (err error) {
	defer func() { // go-smb2 directory listings, see List
		if p := recover(); p != nil {
			err = fmt.Errorf("smb: invalid directory listing from server: %v", p)
		}
	}()
	var walk func(rel string)
	walk = func(rel string) {
		entries, err := s.sh().ReadDir(s.p(rel))
		if err != nil {
			return
		}
		for _, e := range entries {
			if e.IsDir() {
				walk(path.Join(rel, e.Name()))
			}
		}
		_ = s.sh().Remove(s.p(rel))
	}
	walk("")
	return nil
}

// Close closes the share and the connection. Later calls do nothing.
func (s *SMB) Close() error {
	s.closeOnce.Do(func() {
		if s.closeFn != nil {
			s.closeErr = s.closeFn()
			return
		}
		s.redial.shut()
		s.redial.turn <- struct{}{} // an attempt to connect ends first
		defer func() { <-s.redial.turn }()
		s.closeHandles()
		_ = s.share.Umount()
		_ = s.session.Logoff()
		s.closeErr = s.conn.Close()
	})
	return s.closeErr
}
