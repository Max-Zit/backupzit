package gws

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/text/encoding/htmlindex"
)

// rawMessage reads the content of a message out of Gmail's answer
// {"internalDate": "...", "raw": "<base64url>"} while it arrives: a message
// may have 150 MB, too much to hold in memory several times for each of many
// downloads at once.
type rawMessage struct {
	br  *bufio.Reader
	out []byte // decoded, not yet read
	buf []byte
	err error

	state int // of the answer: before, in or after the raw value
	acc   uint32
	bits  uint
	chars int64
	pad   bool

	size int64
	// date is internalDate (when Gmail got the message), head the start of
	// the message; both are complete once Read returned io.EOF.
	date time.Time
	head []byte
}

const (
	rawBefore = iota
	rawInside
	rawAfter
)

// maxMessage bounds a message (Gmail itself takes up to 150 MB); a variable
// for tests. maxHead is how much of it is searched for the subject.
var maxMessage int64 = 200 << 20

const maxHead = 256 << 10

var errBadMessage = errors.New("Gmail sent a message that cannot be read")

func newRawMessage(r io.Reader) *rawMessage {
	// Room for the other fields of the answer.
	return &rawMessage{br: bufio.NewReaderSize(io.LimitReader(r, maxMessage/3*4+16<<20), 32<<10)}
}

func (m *rawMessage) Read(p []byte) (int, error) {
	for len(m.out) == 0 {
		if m.err != nil {
			return 0, m.err
		}
		m.fill()
	}
	n := copy(p, m.out)
	m.out = m.out[n:]
	return n, nil
}

// fill decodes the next part of the content into m.out, or sets m.err.
func (m *rawMessage) fill() {
	fail := func(err error) {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF // the answer ends too early
		}
		m.err = err
	}
	if m.state == rawBefore {
		if c, err := m.token(); err != nil || c != '{' {
			fail(orBad(err))
			return
		}
		more, err := m.fields(true)
		if err != nil {
			fail(err)
			return
		}
		if !more {
			fail(errors.New("Gmail sent the message without its content"))
			return
		}
		m.state = rawInside
	}
	if m.buf == nil {
		m.buf = make([]byte, 0, 32<<10)
	}
	out := m.buf[:0]
	for len(out) < cap(m.buf) {
		c, err := m.br.ReadByte()
		if err != nil {
			fail(err)
			return
		}
		if c == '\\' {
			if c, err = m.escape(); err != nil {
				fail(err)
				return
			}
		} else if c == '"' {
			m.state = rawAfter
			break
		}
		if c == '=' {
			m.pad = true
			continue
		}
		v := base64Value(c)
		if v > 63 || m.pad {
			fail(errBadMessage)
			return
		}
		m.chars++
		m.acc = m.acc<<6 | uint32(v)
		if m.bits += 6; m.bits >= 8 {
			m.bits -= 8
			out = append(out, byte(m.acc>>m.bits)) // #nosec G115 -- the low eight bits are meant
		}
	}
	m.size += int64(len(out))
	if m.size > maxMessage {
		fail(fmt.Errorf("the message is larger than %d MiB", maxMessage>>20))
		return
	}
	if room := maxHead - len(m.head); room > 0 {
		m.head = append(m.head, out[:min(room, len(out))]...)
	}
	m.out = out
	if m.state != rawAfter {
		return
	}
	if m.chars%4 == 1 {
		m.out = nil
		fail(errBadMessage)
		return
	}
	if m.size == 0 {
		fail(errors.New("Gmail sent the message without its content"))
		return
	}
	if _, err := m.fields(false); err != nil {
		m.out = nil
		fail(err)
		return
	}
	m.err = io.EOF
}

func orBad(err error) error {
	if err != nil {
		return err
	}
	return errBadMessage
}

// base64Value is the value of a base64 character in either alphabet; above
// 63: not one.
func base64Value(c byte) byte {
	switch {
	case c >= 'A' && c <= 'Z':
		return c - 'A'
	case c >= 'a' && c <= 'z':
		return c - 'a' + 26
	case c >= '0' && c <= '9':
		return c - '0' + 52
	case c == '-' || c == '+':
		return 62
	case c == '_' || c == '/':
		return 63
	}
	return 0xff
}

// escape reads what follows a backslash, as far as it can be a base64
// character ("\/" or "\u003d").
func (m *rawMessage) escape() (byte, error) {
	c, err := m.br.ReadByte()
	if err != nil {
		return 0, err
	}
	if c == '/' {
		return c, nil
	}
	if c != 'u' {
		return 0, errBadMessage
	}
	var h [4]byte
	if _, err := io.ReadFull(m.br, h[:]); err != nil {
		return 0, err
	}
	v, err := strconv.ParseUint(string(h[:]), 16, 16)
	if err != nil || v > 0x7f {
		return 0, errBadMessage
	}
	return byte(v), nil
}

// token is the next byte that is not white space.
func (m *rawMessage) token() (byte, error) {
	for {
		c, err := m.br.ReadByte()
		if err != nil || c != ' ' && c != '\t' && c != '\r' && c != '\n' {
			return c, err
		}
	}
}

// fields reads the fields of the answer: up to the opening quote of the raw
// value (first: true is returned) or to the end of the answer.
func (m *rawMessage) fields(first bool) (bool, error) {
	for start := first; ; start = false {
		c, err := m.token()
		if err != nil {
			return false, err
		}
		if c == '}' {
			return false, nil
		}
		if !start {
			if c != ',' {
				return false, errBadMessage
			}
			if c, err = m.token(); err != nil {
				return false, err
			}
		}
		if c != '"' {
			return false, errBadMessage
		}
		key, err := m.shortString()
		if err != nil {
			return false, err
		}
		if c, err = m.token(); err != nil || c != ':' {
			return false, orBad(err)
		}
		if c, err = m.token(); err != nil {
			return false, err
		}
		switch {
		case key == "raw":
			if c != '"' || !first {
				return false, errBadMessage
			}
			return true, nil
		case key == "internalDate" && c == '"':
			v, err := m.shortString()
			if err != nil {
				return false, err
			}
			m.date = milliTime(v)
		default:
			if err := m.skip(c); err != nil {
				return false, err
			}
		}
	}
}

// shortString reads the rest of a string whose content is needed; the ones
// expected are short and plain.
func (m *rawMessage) shortString() (string, error) {
	var b []byte
	for {
		c, err := m.br.ReadByte()
		switch {
		case err != nil:
			return "", err
		case c == '"':
			return string(b), nil
		case c == '\\' || len(b) == 256:
			return "", errBadMessage
		}
		b = append(b, c)
	}
}

// skip reads over a value that starts with c.
func (m *rawMessage) skip(c byte) error {
	depth, inString := 0, false
	for {
		switch {
		case inString && c == '\\':
			if _, err := m.br.ReadByte(); err != nil {
				return err
			}
		case c == '"':
			inString = !inString
		case inString:
		case c == '{' || c == '[':
			depth++
		case c == '}' || c == ']':
			depth--
		}
		if depth == 0 && !inString {
			// A number or word ends before the next separator.
			next, err := m.br.Peek(1)
			if err != nil {
				return err
			}
			if c == '"' || c == '}' || c == ']' || strings.IndexByte(",}] \t\r\n", next[0]) >= 0 {
				return nil
			}
		}
		var err error
		if c, err = m.br.ReadByte(); err != nil {
			return err
		}
	}
}

// milliTime reads milliseconds since 1970; zero when they make no date.
func milliTime(s string) time.Time {
	ms, err := strconv.ParseInt(s, 10, 64)
	if err != nil || ms <= 0 || ms > 253402300799000 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

var wordDecoder = mime.WordDecoder{CharsetReader: func(charset string, in io.Reader) (io.Reader, error) {
	e, err := htmlindex.Get(charset)
	if err != nil {
		return nil, err
	}
	return e.NewDecoder().Reader(in), nil
}}

// headerSubject is the decoded subject in the header a message starts with.
// A header that breaks the rules gives what can be read of it, never an
// error: only the file name depends on it.
func headerSubject(head []byte) string {
	var subj []byte
	found := false
	for len(head) > 0 {
		var line []byte
		if i := bytes.IndexByte(head, '\n'); i >= 0 {
			line, head = head[:i], head[i+1:]
		} else {
			line, head = head, nil
		}
		line = bytes.TrimRight(line, "\r")
		if len(line) == 0 {
			break // the body starts
		}
		folded := line[0] == ' ' || line[0] == '\t'
		if found {
			if !folded || len(subj) > 4096 {
				break
			}
			subj = append(append(subj, ' '), bytes.TrimSpace(line)...)
			continue
		}
		if name, v, ok := bytes.Cut(line, []byte(":")); ok && !folded && strings.EqualFold(string(bytes.TrimSpace(name)), "subject") {
			subj, found = append(subj, bytes.TrimSpace(v)...), true
		}
	}
	s := string(subj[:min(len(subj), 8192)])
	if d, err := wordDecoder.DecodeHeader(s); err == nil {
		s = d
	}
	return strings.ToValidUTF8(s, " ")
}
