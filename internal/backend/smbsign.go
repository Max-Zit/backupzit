package backend

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// SMB sessions are signed (0.86): without a signature somebody on the network
// between can take over the session and change or delete the backups. Every
// server can sign, but not for an account it logs in as a guest, and storage
// that works that way must not end with an update. So an account that was never
// signed for goes on unsigned, with a warning; one that was signed for once is
// refused without it from then on, or answering "guest" would be enough to turn
// the signatures off.

// SMBSignedFile is where the agent or the console keeps the servers and accounts
// that were signed for ("" = memory only).
var SMBSignedFile string

// SMBSignedProgram is the program that keeps SMBSignedFile, for the text of a
// refusal: "agent" or "console".
var SMBSignedProgram = "agent"

var smbSigned struct {
	sync.Mutex
	loaded bool
	known  map[string]bool
}

// smbSignedLocked returns the known ones; the caller holds the lock.
func smbSignedLocked() map[string]bool {
	if !smbSigned.loaded {
		smbSigned.loaded, smbSigned.known = true, map[string]bool{}
		if SMBSignedFile != "" {
			var list []string
			if b, err := os.ReadFile(SMBSignedFile); err == nil && json.Unmarshal(b, &list) == nil { // #nosec G304 -- fixed file in the agent's folder (set by the service)
				for _, k := range list {
					smbSigned.known[k] = true
				}
			}
		}
	}
	return smbSigned.known
}

func smbSignedBefore(key string) bool {
	smbSigned.Lock()
	defer smbSigned.Unlock()
	return smbSignedLocked()[key]
}

func noteSMBSigned(key string) {
	smbSigned.Lock()
	defer smbSigned.Unlock()
	known := smbSignedLocked()
	if known[key] {
		return
	}
	known[key] = true
	if SMBSignedFile == "" {
		return
	}
	list := make([]string, 0, len(known))
	for k := range known {
		list = append(list, k)
	}
	b, err := json.Marshal(list)
	if err != nil || os.MkdirAll(filepath.Dir(SMBSignedFile), 0o700) != nil {
		return
	}
	f, err := os.CreateTemp(filepath.Dir(SMBSignedFile), ".smb-signed-*.tmp")
	if err != nil {
		return
	}
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil && cerr == nil {
		err = os.Rename(f.Name(), SMBSignedFile)
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
}

// smbUnsignedRefusal is the error for a server that signed before.
func smbUnsignedRefusal(user string) error {
	accept := "start this program again"
	if SMBSignedFile != "" {
		accept = "delete " + SMBSignedFile + " on the computer of the " + SMBSignedProgram + " and restart the " + SMBSignedProgram
	}
	return fmt.Errorf("smb: the server signed the connection of %s before and does not any more: it logs the account in as a guest, or another computer answers in its place. Nothing was read or written. Check that the account still exists on the server; if unsigned connections are intended, %s", user, accept)
}

// smbVerifyFailed: an answer without the signature that was asked for.
func smbVerifyFailed(err error) bool {
	return err != nil && strings.Contains(err.Error(), "failed signature verification")
}

// loginWatch reads along while an SMB session is set up: the client library
// does not tell that the server logged the account in as a guest, and then
// neither signs nor checks signatures, also when signing is required.
type loginWatch struct {
	net.Conn

	mu    sync.Mutex
	done  bool
	head  []byte // the frame being read: its length and the start of the message
	left  int    // bytes of the frame still to come after head
	guest bool
}

const (
	smbFrameHead   = 4           // length of the message
	smbSessionHead = 64 + 2 + 2  // header, structure size, session flags
	smbGuestOrNull = 0x01 | 0x02 // SMB2_SESSION_FLAG_IS_GUEST, _IS_NULL
	smbSetup       = 1           // SMB2 SESSION_SETUP
	smbMoreToCome  = 0xC0000016  // STATUS_MORE_PROCESSING_REQUIRED
	smbProtocol    = "\xfeSMB"
)

func (w *loginWatch) Read(p []byte) (int, error) {
	n, err := w.Conn.Read(p)
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.done {
		w.see(p[:n])
	}
	return n, err
}

func (w *loginWatch) see(b []byte) {
	for len(b) > 0 {
		if w.left > 0 {
			k := min(w.left, len(b))
			w.left -= k
			b = b[k:]
			continue
		}
		if k := min(smbFrameHead-len(w.head), len(b)); k > 0 {
			w.head = append(w.head, b[:k]...)
			b = b[k:]
			continue
		}
		size := int(binary.BigEndian.Uint32(w.head) & 0xffffff)
		want := smbFrameHead + min(size, smbSessionHead)
		k := min(want-len(w.head), len(b))
		w.head = append(w.head, b[:k]...)
		b = b[k:]
		if len(w.head) < want {
			continue
		}
		m := w.head[smbFrameHead:]
		w.left = size - len(m)
		if len(m) == smbSessionHead && string(m[:4]) == smbProtocol && binary.LittleEndian.Uint16(m[12:]) == smbSetup {
			if st := binary.LittleEndian.Uint32(m[8:]); st == 0 || st == smbMoreToCome {
				w.guest = binary.LittleEndian.Uint16(m[66:])&smbGuestOrNull != 0
			}
		}
		w.head = w.head[:0]
	}
}

// end stops reading along and tells whether the last answer to the login was
// one for a guest or an anonymous user.
func (w *loginWatch) end() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.done, w.head = true, nil
	return w.guest
}

// SMBUnsigned tells whether b is (or wraps) an SMB share whose connection is
// not signed.
func SMBUnsigned(b Backend) bool {
	for b != nil {
		if s, is := b.(*SMB); is {
			return s.unsigned.Load()
		}
		w, is := b.(interface{ Unwrap() Backend })
		if !is {
			break
		}
		b = w.Unwrap()
	}
	return false
}
