package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rc4"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"golang.org/x/crypto/md4" //lint:ignore SA1019 NTLM needs it

	"github.com/masterzen/winrm"
)

// ntlmPeer is the server side of NTLM for the user "admin" with the password
// "pw", and the sealing of WinRM messages; one per connection.
type ntlmPeer struct {
	in, out         *rc4.Cipher
	inSign, outSign []byte
	inSeq, outSeq   uint32
}

const ntlmTestFlags = 0x1 | 0x10 | 0x20 | 0x200 | 0x80000 | 0x20000000 | 0x40000000

func ntlmHMAC(key []byte, parts ...[]byte) []byte {
	h := hmac.New(md5.New, key)
	for _, p := range parts {
		h.Write(p)
	}
	return h.Sum(nil)
}

func ntlmText(s string) []byte {
	var b []byte
	for _, u := range utf16.Encode([]rune(s)) {
		b = binary.LittleEndian.AppendUint16(b, u)
	}
	return b
}

func ntlmChallenge() string {
	le := binary.LittleEndian
	b := le.AppendUint32([]byte("NTLMSSP\x00"), 2)
	b = le.AppendUint32(append(b, 0, 0, 0, 0), 48) // no target name
	b = le.AppendUint32(b, ntlmTestFlags)
	b = append(b, 1, 2, 3, 4, 5, 6, 7, 8, 0, 0, 0, 0, 0, 0, 0, 0)
	b = le.AppendUint32(append(b, 0, 0, 0, 0), 48) // no target info
	return "Negotiate " + base64.StdEncoding.EncodeToString(b)
}

func (p *ntlmPeer) authenticate(m []byte) error {
	field := func(at int) []byte {
		n, off := int(binary.LittleEndian.Uint16(m[at:])), int(binary.LittleEndian.Uint32(m[at+4:]))
		return m[off : off+n]
	}
	nt, key := field(20), append([]byte(nil), field(52)...)
	h := md4.New()
	h.Write(ntlmText("pw"))
	hash := ntlmHMAC(h.Sum(nil), ntlmText("ADMIN"))
	if !hmac.Equal(nt[:16], ntlmHMAC(hash, []byte{1, 2, 3, 4, 5, 6, 7, 8}, nt[16:])) {
		return errors.New("wrong password")
	}
	c, _ := rc4.NewCipher(ntlmHMAC(hash, nt[:16]))
	c.XORKeyStream(key, key)
	derive := func(what string) []byte {
		s := md5.Sum(append(append([]byte(nil), key...), "session key to "+what+" key magic constant\x00"...))
		return s[:]
	}
	*p = ntlmPeer{inSign: derive("client-to-server signing"), outSign: derive("server-to-client signing")}
	p.in, _ = rc4.NewCipher(derive("client-to-server sealing"))
	p.out, _ = rc4.NewCipher(derive("server-to-client sealing"))
	return nil
}

const winRMOctets = "\tContent-Type: application/octet-stream\r\n"

func (p *ntlmPeer) open(body []byte) (string, error) {
	var out []byte
	for {
		i := bytes.Index(body, []byte(winRMOctets))
		if i < 0 {
			return string(out), nil
		}
		length := 0
		if j := bytes.Index(body[:i], []byte("Length=")); j >= 0 {
			length, _ = strconv.Atoi(strings.TrimSpace(strings.SplitN(string(body[j+7:i]), "\r\n", 2)[0]))
		}
		b := body[i+len(winRMOctets):]
		sig, data := b[4:20], append([]byte(nil), b[20:20+length]...)
		body = b[20+length:]
		p.in.XORKeyStream(data, data)
		sum := append([]byte(nil), sig[4:12]...)
		p.in.XORKeyStream(sum, sum)
		seq := binary.LittleEndian.AppendUint32(nil, p.inSeq)
		p.inSeq++
		if !bytes.Equal(sum, ntlmHMAC(p.inSign, seq, data)[:8]) {
			return "", errors.New("wrong signature")
		}
		out = append(out, data...)
	}
}

func (p *ntlmPeer) seal(msg string) []byte {
	seq := binary.LittleEndian.AppendUint32(nil, p.outSeq)
	p.outSeq++
	sum := ntlmHMAC(p.outSign, seq, []byte(msg))[:8]
	data := []byte(msg)
	p.out.XORKeyStream(data, data)
	p.out.XORKeyStream(sum, sum)
	const mark = "--Encrypted Boundary"
	b := fmt.Appendf(nil, "%s\r\n\tContent-Type: application/HTTP-SPNEGO-session-encrypted\r\n\tOriginalContent: type=application/soap+xml;charset=UTF-8;Length=%d\r\n%s\r\n%s", mark, len(msg), mark, winRMOctets)
	b = append(b, 16, 0, 0, 0, 1, 0, 0, 0)
	b = append(append(append(b, sum...), seq...), data...)
	return append(b, mark+"--\r\n"...)
}

type ntlmPeerKey struct{}

// fakeWinRM runs one command that prints output after some empty answers.
type fakeWinRM struct {
	waits  int
	pause  time.Duration
	output string

	mu      sync.Mutex
	command string
	deleted bool
	faults  []string
}

func (f *fakeWinRM) start(t *testing.T) *httptest.Server {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(f.serve))
	srv.Config.ConnContext = func(ctx context.Context, _ net.Conn) context.Context {
		return context.WithValue(ctx, ntlmPeerKey{}, &ntlmPeer{})
	}
	srv.Start()
	t.Cleanup(srv.Close)
	return srv
}

func (f *fakeWinRM) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := r.Context().Value(ntlmPeerKey{}).(*ntlmPeer)
	if a, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Negotiate "); ok {
		m, _ := base64.StdEncoding.DecodeString(a)
		if m[8] == 1 {
			w.Header().Set("WWW-Authenticate", ntlmChallenge())
			w.WriteHeader(http.StatusUnauthorized)
		} else if err := p.authenticate(m); err != nil {
			f.faults = append(f.faults, err.Error())
			w.WriteHeader(http.StatusUnauthorized)
		}
		return
	}
	body, _ := io.ReadAll(r.Body)
	if p.in == nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	msg, err := p.open(body)
	if err != nil {
		f.faults = append(f.faults, err.Error())
	}
	action, inner := "", ""
	const shell = "http://schemas.microsoft.com/wbem/wsman/1/windows/shell/"
	switch {
	case strings.Contains(msg, "transfer/Create"):
		action, inner = "http://schemas.xmlsoap.org/ws/2004/09/transfer/CreateResponse", "<rsp:ShellId>S1</rsp:ShellId>"
	case strings.Contains(msg, "transfer/Delete"):
		f.deleted = true
	case strings.Contains(msg, "shell/Command<"):
		f.command = msg
		action, inner = shell+"CommandResponse", "<rsp:CommandId>C1</rsp:CommandId>"
	case strings.Contains(msg, "shell/Receive<"):
		time.Sleep(f.pause)
		action = shell + "ReceiveResponse"
		if f.waits--; f.waits < 0 {
			inner = `<rsp:Stream Name="stdout" CommandId="C1">` + base64.StdEncoding.EncodeToString([]byte(f.output)) +
				`</rsp:Stream><rsp:CommandState CommandId="C1" State="` + shell + `CommandState/Done"><rsp:ExitCode>7</rsp:ExitCode></rsp:CommandState>`
		}
	}
	w.Header().Set("Content-Type", `multipart/encrypted;protocol="application/HTTP-SPNEGO-session-encrypted";boundary="Encrypted Boundary"`)
	_, _ = w.Write(p.seal(`<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:a="http://schemas.xmlsoap.org/ws/2004/08/addressing" xmlns:rsp="http://schemas.microsoft.com/wbem/wsman/1/windows/shell">` +
		`<s:Header><a:Action>` + action + `</a:Action></s:Header><s:Body>` + inner + `</s:Body></s:Envelope>`))
}

func winRMTestClient(t *testing.T, ctx context.Context, srv *httptest.Server) (*winRMDialer, *winrm.Client) {
	t.Helper()
	d, closeAll := newWinRMDialer(ctx, net.Dial)
	t.Cleanup(closeAll)
	host, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	n, _ := strconv.Atoi(port)
	params := *winrm.DefaultParameters
	params.TransportDecorator = func() winrm.Transporter { return winrm.NewClientNTLMWithDial(d.Dial) }
	c, err := winrm.NewClientWithParameters(winrm.NewEndpoint(host, n, false, false, nil, nil, nil, time.Minute), "admin", "pw", &params)
	if err != nil {
		t.Fatal(err)
	}
	return d, c
}

func shortWinRMSilence(t *testing.T, d time.Duration) {
	old := winRMSilence
	winRMSilence = d
	t.Cleanup(func() { winRMSilence = old })
}

// A machine that works for much longer than the longest silence, and says so
// from time to time, is not cut off.
func TestWinRMSlowMachine(t *testing.T) {
	shortWinRMSilence(t, 600*time.Millisecond)
	f := &fakeWinRM{waits: 8, pause: 250 * time.Millisecond, output: "package installed\r\n"}
	d, c := winRMTestClient(t, t.Context(), f.start(t))
	out, errOut, code, err := d.runWinRM(t.Context(), c, "'x'")
	if err != nil || out != f.output || errOut != "" || code != 7 {
		t.Errorf("%q %q %d %v", out, errOut, code, err)
	}
	if !f.deleted || !strings.Contains(f.command, "EncodedCommand") || len(f.faults) > 0 {
		t.Errorf("shell deleted %v, faults %v, command %.200s", f.deleted, f.faults, f.command)
	}
}

// Of an output without end a part is kept, and the limit of the whole is told.
func TestWinRMOutputLimit(t *testing.T) {
	f := &fakeWinRM{output: strings.Repeat("x", maxDeployOutput+1000)}
	d, c := winRMTestClient(t, t.Context(), f.start(t))
	if out, _, _, err := d.runWinRM(t.Context(), c, "'x'"); err != nil || len(out) != maxDeployOutput {
		t.Errorf("%d bytes, %v", len(out), err)
	}
	f = &fakeWinRM{output: strings.Repeat("x", maxWinRMInput)}
	d, c = winRMTestClient(t, t.Context(), f.start(t))
	if _, _, _, err := d.runWinRM(t.Context(), c, "'x'"); !errors.Is(err, errWinRMTooMuch) {
		t.Errorf("more than the limit: %v", err)
	}
}

// A stop of the installation ends the command on the machine too.
func TestWinRMStopped(t *testing.T) {
	f := &fakeWinRM{waits: 1 << 30, pause: 20 * time.Millisecond}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	d, c := winRMTestClient(t, ctx, f.start(t))
	if _, _, _, err := d.runWinRM(ctx, c, "'x'"); err == nil || !f.deleted {
		t.Errorf("%v, shell deleted %v", err, f.deleted)
	}
}

// An address that is no Windows computer neither holds the installation nor
// fills the memory.
func TestDeployWindowsHostileMachine(t *testing.T) {
	shortWinRMSilence(t, 300*time.Millisecond)
	for name, x := range map[string]struct {
		answer http.HandlerFunc
		want   error
	}{
		"silent in the middle": {func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusUnauthorized)
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-time.After(30 * time.Second):
			}
		}, nil},
		"without end": {func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			b := make([]byte, 1<<16)
			for range 1 << 14 { // 1 GiB
				if _, err := w.Write(b); err != nil {
					return
				}
			}
		}, errWinRMTooMuch},
		"compressed": {func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusUnauthorized)
			z := gzip.NewWriter(w)
			b := make([]byte, 1<<20)
			for range 256 {
				if _, err := z.Write(b); err != nil {
					return
				}
			}
		}, errWinRMCompressed},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(x.answer)
			defer srv.Close()
			host, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
			n, _ := strconv.Atoi(port)
			start := time.Now()
			_, err := (&Server{}).deployWindows(t.Context(), &deployment{}, deployRequest{Host: host, Port: n, OS: "windows", User: "admin", Password: "pw", WinRMHTTP: true}, "https://c", "code")
			if err == nil || x.want != nil && !errors.Is(err, x.want) || time.Since(start) > 15*time.Second {
				t.Errorf("after %s: %v", time.Since(start), err)
			}
		})
	}
}

// The end of the installation closes the connections, a moment later.
func TestWinRMDialerEnds(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	d, closeAll := newWinRMDialer(t.Context(), net.Dial)
	c, err := d.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	closeAll()
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Error("still open")
	}
	if _, err := d.Dial("tcp", srv.Listener.Addr().String()); err == nil {
		t.Error("a new connection after the end")
	}
}

// The name of the header may come in two parts.
func TestWinRMCompressedInParts(t *testing.T) {
	c := &winRMConn{}
	if c.compressed([]byte("HTTP/1.1 200 OK\r\nX: content\r\nConten")) || !c.compressed([]byte("t-EnCoding: gzip")) {
		t.Error("not found")
	}
}
