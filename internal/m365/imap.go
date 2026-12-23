package m365

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

// A small IMAP client (RFC 3501) for one purpose: to add messages to a
// mailbox as they were. Microsoft Graph would store an imported MIME
// message as a draft. It knows only the commands in imapVerbs.

// IMAPAddr is the IMAP server of Exchange Online; tests point it at a local
// one, with its certificate in imapTLS.
var (
	IMAPAddr = "outlook.office365.com:993"
	imapTLS  *tls.Config
)

// SetIMAP points the restore at another server (tests).
func SetIMAP(addr string, c *tls.Config) { IMAPAddr, imapTLS = addr, c }

// imapWait is how long the server may take for one answer or for a part of
// a message.
var imapWait = 5 * time.Minute

// imapError is a NO or BAD of the server; the connection stays usable.
type imapError struct{ status, text string }

func (e *imapError) Error() string {
	return fmt.Sprintf("the mail server answered %s %.300s", e.status, e.text)
}

func (e *imapError) has(words ...string) bool {
	t := strings.ToLower(e.text)
	for _, w := range words {
		if strings.Contains(t, w) {
			return true
		}
	}
	return false
}

// busy: the server asks to try again later.
func (e *imapError) busy() bool {
	return e.has("[unavailable]", "[inuse]", "[limit]", "throttl", "server busy", "try again", "too many")
}

func (e *imapError) full() bool { return e.has("[overquota]", "quota") }

type imapConn struct {
	c    net.Conn
	r    *bufio.Reader
	stop func() bool // detaches the connection from its context
	tag  int
	// delim separates the levels of a folder name.
	delim string
	// limit is the largest message the server takes, 0 if it does not say.
	limit int64
}

// dialIMAP connects and signs in to the mailbox user with an access token.
// The connection closes when ctx ends, which also frees a waiting call.
func dialIMAP(ctx context.Context, user, token string) (*imapConn, error) {
	host, _, err := net.SplitHostPort(IMAPAddr)
	if err != nil {
		return nil, err
	}
	conf := &tls.Config{MinVersion: tls.VersionTLS12}
	if imapTLS != nil {
		conf = imapTLS.Clone()
	}
	conf.ServerName = host
	dctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	nc, err := (&tls.Dialer{Config: conf}).DialContext(dctx, "tcp", IMAPAddr)
	if err != nil {
		return nil, fmt.Errorf("connect to %s: %w", IMAPAddr, err)
	}
	c := &imapConn{c: nc, r: bufio.NewReaderSize(nc, 16<<10), delim: "/"}
	c.stop = context.AfterFunc(ctx, func() { _ = nc.Close() })
	if err := c.greet(user, token); err != nil {
		c.close()
		return nil, err
	}
	return c, nil
}

func (c *imapConn) close() {
	c.stop()
	_ = c.c.Close()
}

// logout says goodbye; its answer does not matter.
func (c *imapConn) logout() {
	_ = c.c.SetDeadline(time.Now().Add(10 * time.Second))
	_ = c.send("LOGOUT", "")
	c.close()
}

func (c *imapConn) greet(user, token string) error {
	_ = c.c.SetDeadline(time.Now().Add(imapWait))
	line, err := c.line()
	if err != nil {
		return err
	}
	if !strings.HasPrefix(line, "* OK") {
		return fmt.Errorf("the mail server refused the connection: %.200s", line)
	}
	if strings.ContainsAny(user, "\x01\r\n") {
		return errors.New("invalid mailbox address")
	}
	auth := base64.StdEncoding.EncodeToString([]byte("user=" + user + "\x01auth=Bearer " + token + "\x01\x01"))
	if _, err := c.cmd("AUTHENTICATE XOAUTH2", auth, nil); err != nil {
		return err
	}
	// The capabilities after the sign-in: only then does a server tell its
	// limit for messages (RFC 7889).
	_, err = c.cmd("CAPABILITY", "", func(l string) {
		for _, f := range strings.Fields(l) {
			if v, ok := strings.CutPrefix(strings.ToUpper(f), "APPENDLIMIT="); ok {
				c.limit, _ = strconv.ParseInt(v, 10, 64)
			}
		}
	})
	if err != nil {
		return err
	}
	_, err = c.cmd("LIST", `"" ""`, func(l string) {
		// * LIST (\Noselect) "/" ""
		if _, rest, ok := strings.Cut(l, ") "); ok && len(rest) > 2 && rest[0] == '"' {
			d := rest[1:2]
			if d == `\` && len(rest) > 3 {
				d = rest[2:3]
			}
			c.delim = d
		}
	})
	return err
}

// maxIMAPLine bounds a line of the server.
const maxIMAPLine = 64 << 10

// line reads one line without its end.
func (c *imapConn) line() (string, error) {
	var b []byte
	for {
		part, err := c.r.ReadSlice('\n')
		b = append(b, part...)
		if err == nil {
			return strings.TrimRight(string(b), "\r\n"), nil
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return "", fmt.Errorf("the connection to the mail server ended: %w", err)
		}
		if len(b) > maxIMAPLine {
			return "", errors.New("the mail server sent a line without end")
		}
	}
}

// send writes a command, after the gate.
func (c *imapConn) send(verb, args string) error {
	if err := imapAllowed(verb, args); err != nil {
		return err
	}
	c.tag++
	s := fmt.Sprintf("B%d %s", c.tag, verb)
	if args != "" {
		s += " " + args
	}
	if _, err := io.WriteString(c.c, s+"\r\n"); err != nil {
		return fmt.Errorf("the connection to the mail server ended: %w", err)
	}
	return nil
}

// cmd sends a command and waits for its end; untagged answers go to each.
func (c *imapConn) cmd(verb, args string, each func(string)) (string, error) {
	_ = c.c.SetDeadline(time.Now().Add(imapWait))
	if err := c.send(verb, args); err != nil {
		return "", err
	}
	return c.finish(each)
}

// finish reads to the tagged answer of the last command.
func (c *imapConn) finish(each func(string)) (string, error) {
	tag := fmt.Sprintf("B%d ", c.tag)
	for {
		l, err := c.line()
		if err != nil {
			return "", err
		}
		// A name in an answer may come as a literal: its bytes follow.
		for strings.HasSuffix(l, "}") {
			i := strings.LastIndexByte(l, '{')
			n, perr := strconv.Atoi(strings.TrimSuffix(l[max(i, 0)+1:], "}"))
			if i < 0 || perr != nil || n < 0 {
				break
			}
			if n > maxIMAPLine {
				return "", errors.New("the mail server sent an answer that is too long")
			}
			buf := make([]byte, n)
			if _, err := io.ReadFull(c.r, buf); err != nil {
				return "", fmt.Errorf("the connection to the mail server ended: %w", err)
			}
			more, err := c.line()
			if err != nil {
				return "", err
			}
			l = l[:i] + string(buf) + more
		}
		if rest, ok := strings.CutPrefix(l, tag); ok {
			status, text, _ := strings.Cut(rest, " ")
			if strings.EqualFold(status, "OK") {
				return text, nil
			}
			return "", &imapError{strings.ToUpper(status), text}
		}
		if strings.HasPrefix(l, "+") {
			// A failed XOAUTH2 explains itself first and wants an empty
			// line before it says NO.
			if _, err := io.WriteString(c.c, "\r\n"); err != nil {
				return "", err
			}
			continue
		}
		if each != nil && strings.HasPrefix(l, "* ") {
			each(l)
		}
	}
}

// exists reports whether there is a folder of this name.
func (c *imapConn) exists(name string) (bool, error) {
	found := false
	_, err := c.cmd("LIST", `"" `+imapQuote(name), func(l string) {
		if strings.HasPrefix(l, "* LIST") {
			found = true
		}
	})
	return found, err
}

func (c *imapConn) create(name string) error {
	_, err := c.cmd("CREATE", imapQuote(name), nil)
	return err
}

// append adds a message of size bytes from src to a folder. The message is
// sent as a literal of exactly that size, so nothing in it can be taken for
// a command. broken tells that the connection is of no use any more.
func (c *imapConn) append(folder string, date time.Time, size int64, src io.Reader) (broken bool, err error) {
	_ = c.c.SetDeadline(time.Now().Add(imapWait))
	args := fmt.Sprintf(`%s (\Seen) "%s" {%d}`, imapQuote(folder), date.UTC().Format("02-Jan-2006 15:04:05 -0700"), size)
	if err := c.send("APPEND", args); err != nil {
		return !errors.Is(err, errGate), err
	}
	// The server refuses before the message is sent, or asks for it.
	tag := fmt.Sprintf("B%d ", c.tag)
	for {
		l, err := c.line()
		if err != nil {
			return true, err
		}
		if strings.HasPrefix(l, "+") {
			break
		}
		if rest, ok := strings.CutPrefix(l, tag); ok {
			status, text, _ := strings.Cut(rest, " ")
			return false, &imapError{strings.ToUpper(status), text}
		}
	}
	n, err := io.CopyBuffer(&deadlineWriter{c.c}, io.LimitReader(src, size), make([]byte, 64<<10))
	if err != nil || n != size {
		// Half a message was announced: only closing takes it back.
		var we *writeError
		if err == nil {
			err = &sourceError{fmt.Errorf("the backup holds %d of its %d bytes", n, size)}
		} else if !errors.As(err, &we) {
			err = &sourceError{err}
		}
		return true, err
	}
	_ = c.c.SetDeadline(time.Now().Add(imapWait))
	if _, err := io.WriteString(c.c, "\r\n"); err != nil {
		return true, fmt.Errorf("the connection to the mail server ended: %w", err)
	}
	_, err = c.finish(nil)
	var ie *imapError
	return err != nil && !errors.As(err, &ie), err
}

// sourceError is a message that cannot be read from the backup.
type sourceError struct{ err error }

func (e *sourceError) Error() string { return e.err.Error() }
func (e *sourceError) Unwrap() error { return e.err }

type writeError struct{ err error }

func (e *writeError) Error() string {
	return "the connection to the mail server ended: " + e.err.Error()
}

// deadlineWriter gives every part of a message its own time.
type deadlineWriter struct{ c net.Conn }

func (w *deadlineWriter) Write(p []byte) (int, error) {
	_ = w.c.SetDeadline(time.Now().Add(imapWait))
	n, err := w.c.Write(p)
	if err != nil {
		return n, &writeError{err}
	}
	return n, nil
}

// imapQuote is a folder name as a quoted string in modified UTF-7.
func imapQuote(name string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(utf7(name)) + `"`
}

var utf7Base64 = base64.NewEncoding("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+,").WithPadding(base64.NoPadding)

// utf7 encodes a folder name in modified UTF-7 (RFC 3501 5.1.3).
func utf7(s string) string {
	var b strings.Builder
	var run []rune
	flush := func() {
		if len(run) == 0 {
			return
		}
		var raw []byte
		for _, u := range utf16.Encode(run) {
			raw = append(raw, byte(u>>8), byte(u)) // #nosec G115 -- both halves of the unit
		}
		b.WriteString("&" + utf7Base64.EncodeToString(raw) + "-")
		run = run[:0]
	}
	for _, r := range s {
		if r < 0x20 || r > 0x7e {
			run = append(run, r)
			continue
		}
		flush()
		if r == '&' {
			b.WriteString("&-")
		} else {
			b.WriteRune(r)
		}
	}
	flush()
	return b.String()
}
