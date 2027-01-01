package backend

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5" // #nosec G501 -- NTLM needs it
	"crypto/sha256"
	"encoding/binary"
	"io"
	"net"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf16"

	"golang.org/x/crypto/md4" //lint:ignore SA1019 NTLM needs it
)

// loginServer is as much of an SMB 2.1 server as a login and opening a share
// need. It keeps what the client asked for.
type loginServer struct {
	ln net.Listener

	mu         sync.Mutex
	guestFirst bool // says "guest" in its first answer already
	guest      bool // logs everybody in as a guest
	noSign     bool // does not sign its answers
	modes      []byte
	signed     []bool // whether the client signed when it opened the share
}

const loginPassword = "right horse"

func startLoginServer(t *testing.T) *loginServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &loginServer{ln: ln}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(c)
		}
	}()
	return s
}

func (s *loginServer) set(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

func utf16Bytes(v string) []byte {
	var b []byte
	for _, u := range utf16.Encode([]rune(v)) {
		b = binary.LittleEndian.AppendUint16(b, u)
	}
	return b
}

func md5Mac(key, data []byte) []byte {
	h := hmac.New(md5.New, key)
	h.Write(data)
	return h.Sum(nil)
}

// tlv is a short DER element.
func tlv(tag byte, parts ...[]byte) []byte {
	b := bytes.Join(parts, nil)
	return append([]byte{tag, byte(len(b))}, b...)
}

func (s *loginServer) serve(c net.Conn) {
	defer c.Close()
	le := binary.LittleEndian
	challenge := make([]byte, 60) // no target name, an empty target info
	copy(challenge, "NTLMSSP\x00")
	le.PutUint32(challenge[8:], 2)
	le.PutUint32(challenge[16:], 56)
	le.PutUint32(challenge[20:], 0x00800205) // target info, NTLM, target, Unicode
	copy(challenge[24:], "8 bytes!")
	le.PutUint16(challenge[40:], 4)
	le.PutUint16(challenge[42:], 4)
	le.PutUint32(challenge[44:], 56)
	token := tlv(0xa1, tlv(0x30,
		tlv(0xa0, []byte{0x0a, 1, 1}),
		tlv(0xa1, []byte{0x06, 0x0a, 0x2b, 6, 1, 4, 1, 0x82, 0x37, 2, 2, 0x0a}),
		tlv(0xa2, tlv(0x04, challenge))))
	var key []byte
	setups := 0
	for {
		head := make([]byte, 4)
		if _, err := io.ReadFull(c, head); err != nil {
			return
		}
		req := make([]byte, binary.BigEndian.Uint32(head))
		if _, err := io.ReadFull(c, req); err != nil {
			return
		}
		s.mu.Lock()
		guestFirst, guest, noSign := s.guestFirst, s.guest, s.noSign
		cmd := le.Uint16(req[12:])
		var status uint32
		var body []byte
		sign := false
		switch cmd {
		case 0: // negotiate
			s.modes = append(s.modes, req[64+4])
			body = make([]byte, 64)
			le.PutUint16(body, 65)
			body[2] = 1 // signing enabled, not required
			le.PutUint16(body[4:], 0x0210)
			for _, at := range []int{28, 32, 36} {
				le.PutUint32(body[at:], 65536)
			}
		case 1: // session setup
			body = make([]byte, 8)
			le.PutUint16(body, 9)
			if setups++; setups == 1 {
				status = 0xC0000016
				if guestFirst {
					body[2] = 1
				}
				le.PutUint16(body[4:], 72)
				le.PutUint16(body[6:], uint16(len(token)))
				body = append(body, token...)
				break
			}
			if guest || guestFirst {
				body[2] = 1
			}
			auth := req[bytes.Index(req, []byte("NTLMSSP\x00")):]
			proof := auth[le.Uint32(auth[24:]):][:16]
			h := md4.New()
			h.Write(utf16Bytes(loginPassword))
			key = md5Mac(md5Mac(h.Sum(nil), utf16Bytes("BACKUP")), proof)
		case 3: // tree connect
			s.signed = append(s.signed, le.Uint32(req[16:])&8 != 0)
			body = make([]byte, 16)
			le.PutUint16(body, 16)
			body[2] = 1
			sign = !guest && !guestFirst && !noSign
		default:
			body = []byte{4, 0, 0, 0}
			sign = !guest && !guestFirst && !noSign
		}
		s.mu.Unlock()
		res := make([]byte, 64, 64+len(body))
		copy(res, "\xfeSMB")
		le.PutUint16(res[4:], 64)
		le.PutUint32(res[8:], status)
		le.PutUint16(res[12:], cmd)
		le.PutUint16(res[14:], 10)
		le.PutUint32(res[16:], 1)
		copy(res[24:32], req[24:32])
		res[36], res[40] = 1, 7
		if cmd == 0 {
			res[40] = 0
		}
		res = append(res, body...)
		if sign {
			res[16] |= 8
			h := hmac.New(sha256.New, key)
			h.Write(res)
			copy(res[48:64], h.Sum(nil))
		}
		if _, err := c.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(res))), res...)); err != nil {
			return
		}
	}
}

func (s *loginServer) open(t *testing.T) (*SMB, error) {
	t.Helper()
	u, err := url.Parse("smb://backup@" + s.ln.Addr().String() + "/share/pc")
	if err != nil {
		t.Fatal(err)
	}
	be, err := OpenSMB(context.Background(), u, Options{SMBPassword: loginPassword})
	if err == nil {
		t.Cleanup(func() { _ = be.conn.Close() })
	}
	return be, err
}

func forgetSMBSigned(t *testing.T, file string) {
	t.Helper()
	smbSigned.Lock()
	defer smbSigned.Unlock()
	SMBSignedFile, smbSigned.loaded, smbSigned.known = file, false, nil
}

// The connection is signed, also when the server only allows it. After that
// nothing gets the same account to go on without signatures, also after a
// restart.
func TestSMBSigned(t *testing.T) {
	file := filepath.Join(t.TempDir(), "state", "smb-signed.json")
	forgetSMBSigned(t, file)
	defer forgetSMBSigned(t, "")
	s := startLoginServer(t)
	be, err := s.open(t)
	if err != nil {
		t.Fatal(err)
	}
	s.set(func() {
		if SMBUnsigned(be) || len(s.modes) != 1 || s.modes[0] != 2 || !s.signed[0] {
			t.Fatalf("unsigned %v, asked for %v, signed %v", SMBUnsigned(be), s.modes, s.signed)
		}
	})
	forgetSMBSigned(t, file) // a restart
	for what, f := range map[string]func(){
		"guest":              func() { s.guest, s.guestFirst, s.noSign = true, false, false },
		"guest at once":      func() { s.guest, s.guestFirst, s.noSign = false, true, false },
		"answers not signed": func() { s.guest, s.guestFirst, s.noSign = false, false, true },
	} {
		s.set(f)
		if _, err := s.open(t); err == nil || !strings.Contains(err.Error(), "signed the connection of backup before") || !strings.Contains(err.Error(), file) {
			t.Errorf("%s: %v", what, err)
		}
	}
	s.set(func() {
		if len(bytes.Trim(s.modes, "\x02")) > 0 {
			t.Errorf("asked for %v", s.modes)
		}
	})
}

// Storage that logs the account in as a guest worked before 0.86 and goes on,
// and is told as not signed.
func TestSMBGuestGoesOn(t *testing.T) {
	forgetSMBSigned(t, "")
	for what, f := range map[string]func(*loginServer){
		"guest":              func(s *loginServer) { s.guest = true },
		"guest at once":      func(s *loginServer) { s.guestFirst = true },
		"answers not signed": func(s *loginServer) { s.noSign = true },
	} {
		s := startLoginServer(t)
		s.set(func() { f(s) })
		for range 2 {
			be, err := s.open(t)
			if err != nil {
				t.Errorf("%s: %v", what, err)
			} else if !SMBUnsigned(be) {
				t.Errorf("%s: told as signed", what)
			}
		}
	}
}

// The login is understood however the answers are cut on the way.
func TestLoginWatchPieces(t *testing.T) {
	frame := func(cmd, flags byte, size int) []byte {
		b := make([]byte, 4+size)
		binary.BigEndian.PutUint32(b, uint32(size))
		copy(b[4:], "\xfeSMB")
		b[4+12] = cmd
		if size >= smbSessionHead {
			b[4+66] = flags
		}
		return b
	}
	stream := bytes.Join([][]byte{frame(0, 1, 200), {0, 0, 0, 0}, frame(1, 0, 90), frame(3, 0, 65), frame(1, 1, 68), frame(3, 0, 300)}, nil)
	for n := 1; n < 100; n++ {
		w := &loginWatch{}
		for b := stream; len(b) > 0; {
			k := min(n, len(b))
			w.see(b[:k])
			b = b[k:]
		}
		if !w.end() {
			t.Fatalf("pieces of %d bytes: guest not seen", n)
		}
	}
}

// The refusal names the program that keeps the list.
func TestSMBRefusalNamesTheProgram(t *testing.T) {
	old := SMBSignedProgram
	defer func() { SMBSignedProgram = old }()
	defer forgetSMBSigned(t, "")
	for _, c := range []struct{ file, program, want string }{
		{"", "agent", "start this program again"},
		{"/var/lib/x/smb-signed.json", "agent", "delete /var/lib/x/smb-signed.json on the computer of the agent and restart the agent"},
		{"/var/lib/backupzit/smb-signed.json", "console", "delete /var/lib/backupzit/smb-signed.json on the computer of the console and restart the console"},
	} {
		forgetSMBSigned(t, c.file)
		SMBSignedProgram = c.program
		if err := smbUnsignedRefusal("u"); !strings.HasSuffix(err.Error(), c.want) {
			t.Errorf("%v", err)
		}
	}
}
