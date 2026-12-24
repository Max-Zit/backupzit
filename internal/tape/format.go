package tape

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/crypto/argon2"
)

// Block sizes.
const (
	DefaultBlockSize = 256 << 10
	MinBlockSize     = 64 << 10
	MaxBlockSize     = 1 << 20
)

// FormatVersion is the on-tape format this code writes and reads.
const FormatVersion = 1

const (
	labelMagic  = "BZTAPE01"
	recordMagic = "BZTREC01"
	frameHead   = 12 // magic and length
	labelMACLen = sha256.Size
	// maxLabelBody bounds the label's JSON, maxRecordHeader a record
	// header's JSON (both must fit in one block of MinBlockSize).
	maxLabelBody    = 4 << 10
	maxRecordHeader = 16 << 10
	// MaxObjectSize bounds one object on tape: packs are at most a few
	// hundred MiB, a session catalog of a very large set some tens.
	MaxObjectSize = 1 << 30
	// maxSeq bounds the sequence number of a tape in its set, maxSession
	// the sessions of a set, maxFile the tape files of a tape.
	maxSeq     = 100000
	maxSession = 1000000
	maxFile    = 1 << 24
	// maxCatalogEntries bounds the entries of one catalog.
	maxCatalogEntries = 20_000_000
)

// Errors of the format.
var (
	ErrNotLabel  = errors.New("tape: no BackupZit tape label (a blank or foreign tape)")
	ErrLabelMAC  = errors.New("tape: the tape label does not belong to this tape set (foreign or altered tape)")
	ErrBadRecord = errors.New("tape: damaged or foreign record")
)

// Label is tape file 0 of every BackupZit tape.
type Label struct {
	Format    int       `json:"format"`
	UUID      string    `json:"uuid"`
	Barcode   string    `json:"barcode,omitempty"`
	Pool      string    `json:"pool,omitempty"`
	SetID     string    `json:"set_id,omitempty"`
	Seq       int       `json:"seq,omitempty"`
	BlockSize int       `json:"block_size"`
	Created   time.Time `json:"created"`
	ConsoleID string    `json:"console_id,omitempty"`
}

// NewUUID returns a random UUID (version 4) in its text form.
func NewUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// ValidUUID reports whether s is a UUID in lower-case text form.
func ValidUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !isHex(c) {
				return false
			}
		}
	}
	return true
}

func isHex(c byte) bool { return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' }

func validHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isHex(s[i]) {
			return false
		}
	}
	return true
}

// validText: printable ASCII without quotes or backslashes, at most max
// bytes (barcodes, pool names, console IDs).
func validText(s string, maxLen int) bool {
	if len(s) > maxLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c > 0x7e || c == '"' || c == '\\' {
			return false
		}
	}
	return true
}

// ValidBarcode reports whether s can be a barcode (volume tag).
func ValidBarcode(s string) bool { return validText(s, 32) }

// ValidPool reports whether s can be a pool name.
func ValidPool(s string) bool { return validText(s, 64) }

// ValidBlockSize reports whether n is a supported block size.
func ValidBlockSize(n int) bool { return n >= MinBlockSize && n <= MaxBlockSize && n%1024 == 0 }

func (l *Label) validate() error {
	switch {
	case l.Format != FormatVersion:
		return fmt.Errorf("tape label: unsupported format %d", l.Format)
	case !ValidUUID(l.UUID):
		return errors.New("tape label: bad tape UUID")
	case l.SetID != "" && !ValidUUID(l.SetID):
		return errors.New("tape label: bad set ID")
	case !ValidBarcode(l.Barcode):
		return errors.New("tape label: bad barcode")
	case !ValidPool(l.Pool):
		return errors.New("tape label: bad pool name")
	case l.Seq < 0 || l.Seq > maxSeq || (l.SetID != "" && l.Seq < 1):
		return errors.New("tape label: bad sequence number")
	case !ValidBlockSize(l.BlockSize):
		return fmt.Errorf("tape label: unsupported block size %d", l.BlockSize)
	case !validText(l.ConsoleID, 128):
		return errors.New("tape label: bad console ID")
	}
	return nil
}

// unboundKey authenticates labels of tapes that belong to no set yet
// (labelled blank tapes): it only detects damage, not foreign tapes.
var unboundKey = []byte("backupzit tape label without a set")

// LabelKey derives the key that authenticates the labels of a tape set
// from the password of the set's repository (the copy job's key). Argon2id
// as for the repository's own keys, so a tape's label does not make the
// password cheaper to guess than its key files do.
// A set without encryption has no password: its key is known to anyone, so
// its labels tell the sets apart and show damage, no more (#124).
func LabelKey(password, setID string) []byte {
	if setID == "" {
		return nil
	}
	return argon2.IDKey([]byte(password), []byte("backupzit-tape-label-v1:"+setID), 3, 64*1024, 4, 32)
}

// EncodeLabel returns the label block (blockSize bytes): magic, length,
// JSON, HMAC-SHA256 over all of it with key (unboundKey when nil), zero
// padding.
func EncodeLabel(l *Label, key []byte) ([]byte, error) {
	if err := l.validate(); err != nil {
		return nil, err
	}
	body, err := json.Marshal(l)
	if err != nil {
		return nil, err
	}
	if len(body) > maxLabelBody {
		return nil, errors.New("tape label too large")
	}
	b := make([]byte, l.BlockSize)
	copy(b, labelMagic)
	binary.BigEndian.PutUint32(b[8:], uint32(len(body))) // #nosec G115 -- at most maxLabelBody
	copy(b[frameHead:], body)
	end := frameHead + len(body)
	copy(b[end:], labelMAC(b[:end], key))
	return b, nil
}

func labelMAC(data, key []byte) []byte {
	if key == nil {
		key = unboundKey
	}
	m := hmac.New(sha256.New, key)
	m.Write(data)
	return m.Sum(nil)
}

// DecodeLabel parses a label block without checking its MAC (inventory:
// the set's key is not known). ErrNotLabel: not a BackupZit tape.
func DecodeLabel(block []byte) (*Label, error) {
	l, _, err := decodeLabel(block)
	return l, err
}

func decodeLabel(block []byte) (*Label, int, error) {
	if len(block) < frameHead || string(block[:8]) != labelMagic {
		return nil, 0, ErrNotLabel
	}
	n := binary.BigEndian.Uint32(block[8:frameHead])
	if n == 0 || n > maxLabelBody || int(n)+frameHead+labelMACLen > len(block) {
		return nil, 0, fmt.Errorf("%w: bad label length", ErrNotLabel)
	}
	end := frameHead + int(n)
	var l Label
	dec := json.NewDecoder(bytes.NewReader(block[frameHead:end]))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&l); err != nil {
		return nil, 0, fmt.Errorf("%w: %v", ErrNotLabel, err)
	}
	if err := l.validate(); err != nil {
		return nil, 0, err
	}
	if len(block) != l.BlockSize {
		return nil, 0, fmt.Errorf("tape label: block of %d bytes, the label says %d", len(block), l.BlockSize)
	}
	return &l, end, nil
}

// VerifyLabel parses a label block and checks its MAC with key (the set's
// LabelKey; nil for a tape that belongs to no set). ErrLabelMAC: the label
// was made with another key (a tape of another set or console) or altered.
func VerifyLabel(block, key []byte) (*Label, error) {
	l, end, err := decodeLabel(block)
	if err != nil {
		return nil, err
	}
	if l.SetID == "" {
		key = nil
	} else if key == nil {
		return nil, errors.New("tape label: the key of its tape set is needed to verify it")
	}
	if !hmac.Equal(block[end:end+labelMACLen], labelMAC(block[:end], key)) {
		return nil, ErrLabelMAC
	}
	return l, nil
}

// Record kinds.
const (
	KindSession = "s"
	KindObject  = "o"
	KindTrailer = "t"
)

// RecordHeader starts every record (and every part of a spanned one).
// Size and SHA256 are those of the whole object; Offset is where this part
// starts in it. A part runs to the end of the object or to the filemark
// that closed its tape (then the next tape holds the rest).
type RecordHeader struct {
	Kind    string         `json:"k"`
	Name    string         `json:"n,omitempty"`
	Size    int64          `json:"z"`
	SHA256  string         `json:"h,omitempty"`
	Offset  int64          `json:"o,omitempty"`
	Session *SessionHeader `json:"s,omitempty"`
}

// SessionHeader describes a session; on a tape that continues a session
// Continues says from where.
type SessionHeader struct {
	SetID     string        `json:"set_id"`
	Session   int           `json:"session"`
	RunID     int64         `json:"run_id,omitempty"`
	Time      time.Time     `json:"time"`
	Full      bool          `json:"full,omitempty"`
	Seq       int           `json:"seq"`
	Continues *Continuation `json:"continues,omitempty"`
}

// Continuation is where a spanned session left its previous tape.
type Continuation struct {
	Seq    int    `json:"seq"`
	Name   string `json:"name,omitempty"`
	Offset int64  `json:"offset,omitempty"`
}

// ValidObjectName reports whether name is a repository object name that
// may be on tape: config, keys/<hex>, index/<hex>, snapshots/<hex>,
// recover/<name>, data/<2 hex>/<hex>. No other folders, no "..", no
// backslashes or absolute paths: names from a tape become file names in
// the mirror and the staging folder.
func ValidObjectName(name string) bool {
	if name == "config" {
		return true
	}
	parts := strings.Split(name, "/")
	switch parts[0] {
	case "keys", "index", "snapshots":
		return len(parts) == 2 && validHex64(parts[1])
	case "recover":
		return len(parts) == 2 && validFileName(parts[1])
	case "data":
		return len(parts) == 3 && validHex64(parts[2]) && parts[1] == parts[2][:2]
	}
	return false
}

func validFileName(s string) bool {
	if s == "" || len(s) > 128 || s == "." || s == ".." {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

func (h *RecordHeader) validate() error {
	if h.Size < 0 || h.Size > MaxObjectSize || h.Offset < 0 || h.Offset > h.Size {
		return fmt.Errorf("%w: bad size or offset", ErrBadRecord)
	}
	switch h.Kind {
	case KindSession:
		s := h.Session
		if s == nil || h.Size != 0 || h.Name != "" || !ValidUUID(s.SetID) || s.Session < 1 || s.Session > maxSession || s.Seq < 1 || s.Seq > maxSeq {
			return fmt.Errorf("%w: bad session header", ErrBadRecord)
		}
		if c := s.Continues; c != nil && (c.Seq < 1 || c.Seq > maxSeq || c.Offset < 0 || c.Offset > MaxObjectSize || (c.Name != "" && !ValidObjectName(c.Name))) {
			return fmt.Errorf("%w: bad continuation", ErrBadRecord)
		}
	case KindObject:
		if !ValidObjectName(h.Name) || !validHex64(h.SHA256) || h.Session != nil {
			return fmt.Errorf("%w: bad object header", ErrBadRecord)
		}
	case KindTrailer:
		if h.Name != "" || !validHex64(h.SHA256) || h.Session != nil {
			return fmt.Errorf("%w: bad trailer header", ErrBadRecord)
		}
	default:
		return fmt.Errorf("%w: unknown record kind", ErrBadRecord)
	}
	return nil
}

// encodeRecordHead returns the start of a record: magic, length, JSON.
func encodeRecordHead(h *RecordHeader) ([]byte, error) {
	if err := h.validate(); err != nil {
		return nil, err
	}
	body, err := json.Marshal(h)
	if err != nil {
		return nil, err
	}
	if len(body) > maxRecordHeader {
		return nil, errors.New("tape: record header too large")
	}
	b := make([]byte, frameHead, frameHead+len(body))
	copy(b, recordMagic)
	binary.BigEndian.PutUint32(b[8:], uint32(len(body))) // #nosec G115 -- at most maxRecordHeader
	return append(b, body...), nil
}

// DecodeRecordHead parses the record header at the start of a block and
// returns it with the number of bytes it takes (the payload follows).
func DecodeRecordHead(block []byte) (*RecordHeader, int, error) {
	if len(block) < frameHead || string(block[:8]) != recordMagic {
		return nil, 0, fmt.Errorf("%w: no record at this position", ErrBadRecord)
	}
	n := binary.BigEndian.Uint32(block[8:frameHead])
	if n == 0 || n > maxRecordHeader || int(n)+frameHead > len(block) {
		return nil, 0, fmt.Errorf("%w: bad header length", ErrBadRecord)
	}
	end := frameHead + int(n)
	var h RecordHeader
	dec := json.NewDecoder(bytes.NewReader(block[frameHead:end]))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&h); err != nil {
		return nil, 0, fmt.Errorf("%w: %v", ErrBadRecord, err)
	}
	if err := h.validate(); err != nil {
		return nil, 0, err
	}
	return &h, end, nil
}

// CatalogEntry is one part of an object on tape: Name, Size and SHA256 of
// the whole object, Offset and Length of the part, its SHA-256, and where
// it is: tape Seq of the set, tape File and first Block in that file.
type CatalogEntry struct {
	Name       string `json:"n"`
	Size       int64  `json:"z"`
	SHA256     string `json:"h"`
	Offset     int64  `json:"o,omitempty"`
	Length     int64  `json:"l"`
	PartSHA256 string `json:"p"`
	Seq        int    `json:"q"`
	File       int    `json:"f"`
	Block      int64  `json:"b"`
}

// TapeRef names a tape of a set.
type TapeRef struct {
	Seq     int    `json:"seq"`
	UUID    string `json:"uuid"`
	Barcode string `json:"barcode,omitempty"`
}

// Catalog lists what a session wrote (the trailer record's payload).
type Catalog struct {
	SetID   string         `json:"set_id"`
	Session int            `json:"session"`
	Full    bool           `json:"full,omitempty"`
	Time    time.Time      `json:"time"`
	Tapes   []TapeRef      `json:"tapes"`
	Entries []CatalogEntry `json:"entries"`
}

func (e *CatalogEntry) validate() error {
	switch {
	case e.Name != "" && !ValidObjectName(e.Name):
		return fmt.Errorf("catalog: bad object name %q", e.Name)
	case e.Size < 0 || e.Size > MaxObjectSize || e.Offset < 0 || e.Length < 0 || e.Offset+e.Length > e.Size:
		return fmt.Errorf("catalog: bad size of %s", e.Name)
	case !validHex64(e.SHA256) || !validHex64(e.PartSHA256):
		return fmt.Errorf("catalog: bad checksum of %s", e.Name)
	case e.Seq < 1 || e.Seq > maxSeq || e.File < 1 || e.File > maxFile || e.Block < 0 || e.Block > 1<<40:
		return fmt.Errorf("catalog: bad position of %s", e.Name)
	}
	return nil
}

// Validate checks a catalog read from a tape, the mirror or the console.
func (c *Catalog) Validate() error {
	if !ValidUUID(c.SetID) || c.Session < 1 || c.Session > maxSession {
		return errors.New("catalog: bad set or session")
	}
	if len(c.Entries) > maxCatalogEntries || len(c.Tapes) > maxSeq {
		return errors.New("catalog: too many entries")
	}
	for _, t := range c.Tapes {
		if t.Seq < 1 || t.Seq > maxSeq || !ValidUUID(t.UUID) || !ValidBarcode(t.Barcode) {
			return errors.New("catalog: bad tape reference")
		}
	}
	for i := range c.Entries {
		if err := c.Entries[i].validate(); err != nil {
			return err
		}
	}
	return nil
}

// DecodeCatalog parses and validates a catalog.
func DecodeCatalog(b []byte) (*Catalog, error) {
	if len(b) > MaxObjectSize {
		return nil, errors.New("catalog too large")
	}
	var c Catalog
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("catalog: %w", err)
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}
