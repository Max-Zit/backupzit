package tape

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// TapeInfo is a tape a writer used.
type TapeInfo struct {
	Seq     int    `json:"seq"`
	UUID    string `json:"uuid"`
	Barcode string `json:"barcode,omitempty"`
	// Bytes is what this writer put on it; Full that it reached its early
	// warning zone (no further session is appended to it); NextFile the
	// tape file number the next session on it gets.
	Bytes    int64 `json:"bytes"`
	Full     bool  `json:"full,omitempty"`
	NextFile int   `json:"next_file"`
}

// NextTapeFunc makes a tape for sequence number seq of the set ready in a
// drive and returns the drive and the tape's barcode ("" if none): a blank
// tape or one that may be overwritten. The writer labels it. The tape
// before it is done; the function unloads it as needed.
type NextTapeFunc func(ctx context.Context, seq int) (Drive, string, error)

// WriterConfig configures a Writer.
type WriterConfig struct {
	BlockSize int
	Pool      string
	SetID     string
	ConsoleID string
	// Key authenticates the labels (LabelKey of the set).
	Key     []byte
	Session int
	RunID   int64
	Full    bool
	Time    time.Time
	// NextTape is called when a tape is full (spanning); nil: a full tape
	// fails the session.
	NextTape NextTapeFunc
	// NextFile is, when appending, the tape file the set's state says the
	// next session gets (TapeInfo.NextFile; 0: not known). A tape whose data
	// ends before it is refused.
	NextFile int
}

// Writer writes one session of a tape set.
type Writer struct {
	cfg     WriterConfig
	d       Drive
	buf     []byte
	cur     TapeInfo
	file    int
	block   int64
	tapes   []TapeInfo
	entries []CatalogEntry
	// ew: the tape is in its early warning zone; full: a block could not
	// be written. Either way the next record goes to the next tape (the
	// trailer only on full).
	ew, full bool
	records  int
	bytes    int64
	done     bool
}

func (cfg *WriterConfig) check() error {
	if cfg.BlockSize == 0 {
		cfg.BlockSize = DefaultBlockSize
	}
	if !ValidBlockSize(cfg.BlockSize) {
		return fmt.Errorf("tape: unsupported block size %d (64 KiB to 1 MiB, a multiple of 1 KiB)", cfg.BlockSize)
	}
	if !ValidUUID(cfg.SetID) || cfg.Session < 1 || cfg.Session > maxSession || cfg.Key == nil {
		return errors.New("tape: writer needs a set ID, a session number and the set's key")
	}
	if !ValidPool(cfg.Pool) {
		return errors.New("tape: bad pool name")
	}
	if cfg.Time.IsZero() {
		cfg.Time = time.Now().UTC()
	}
	return nil
}

// NewTapeWriter starts a session on a tape that is labelled now as
// sequence number seq of the set (the first tape of a new set, or a new
// tape for a set whose last tape is full). Whatever the tape held is
// overwritten: the caller made sure it is blank or may be recycled.
func NewTapeWriter(ctx context.Context, cfg WriterConfig, d Drive, barcode string, seq int) (*Writer, error) {
	if err := cfg.check(); err != nil {
		return nil, err
	}
	w := &Writer{cfg: cfg, d: d, buf: make([]byte, cfg.BlockSize)}
	if err := w.startTape(barcode, seq); err != nil {
		return nil, err
	}
	if err := w.sessionHeader(ctx, nil); err != nil {
		return nil, err
	}
	return w, nil
}

// AppendWriter starts a session at the end of the data of the loaded tape,
// whose label (l) the caller read and verified.
func AppendWriter(ctx context.Context, cfg WriterConfig, d Drive, l *Label) (*Writer, error) {
	if err := cfg.check(); err != nil {
		return nil, err
	}
	if l.SetID != cfg.SetID || l.BlockSize != cfg.BlockSize {
		return nil, errors.New("tape: the loaded tape belongs to another set or has another block size")
	}
	if err := d.SetBlockSize(0); err != nil {
		return nil, fmt.Errorf("set variable blocks: %w", err)
	}
	if st, err := d.Status(); err == nil && st.WriteProtect {
		return nil, ErrWriteProtected
	}
	file, err := endOfData(d)
	if err != nil {
		return nil, err
	}
	if cfg.NextFile > 0 && file < cfg.NextFile {
		return nil, fmt.Errorf("tape %d of the set ends at tape file %d, before the end of its earlier sessions (file %d): nothing appended (the tape was overwritten or is another copy)", l.Seq, file, cfg.NextFile)
	}
	w := &Writer{cfg: cfg, d: d, buf: make([]byte, cfg.BlockSize), file: file}
	w.cur = TapeInfo{Seq: l.Seq, UUID: l.UUID, Barcode: l.Barcode}
	if err := w.sessionHeader(ctx, nil); err != nil {
		return nil, err
	}
	return w, nil
}

// endOfData goes to the end of the recorded data and returns the number
// of the tape file that starts there. A last file without its filemark
// (the agent stopped in the middle of a session) is ended first, so the
// next session starts in a file of its own at block 0 (review M3).
func endOfData(d Drive) (int, error) {
	if err := d.SeekEOD(); err != nil {
		return 0, fmt.Errorf("go to the end of the data: %w", err)
	}
	if st, err := d.Status(); err == nil && st.File >= 0 && st.Block >= 0 {
		if st.Block != 0 {
			if err := endOpenFile(d); err != nil {
				return 0, err
			}
			if st, err = d.Status(); err != nil || st.Block != 0 || st.File < 0 {
				return 0, errors.New("tape: the unfinished tape file could not be ended")
			}
		}
		if st.File < 1 || st.File > maxFile {
			return 0, fmt.Errorf("tape: end of data at file %d, not after a label", st.File)
		}
		return int(st.File), nil
	}
	// The driver does not know the file number: count the filemarks.
	if err := d.Rewind(); err != nil {
		return 0, err
	}
	n := 0
	for {
		err := d.SpaceFiles(1)
		if errors.Is(err, ErrBlank) {
			break
		}
		if err != nil {
			return 0, fmt.Errorf("count the tape files: %w", err)
		}
		n++
		if n > maxFile {
			return 0, errors.New("tape: too many tape files")
		}
	}
	if n < 1 {
		return 0, errors.New("tape: no label file on the tape")
	}
	// Blocks after the last filemark: an unfinished file.
	open := false
	if err := d.Rewind(); err != nil {
		return 0, err
	}
	if err := d.SpaceFiles(n); err != nil {
		return 0, fmt.Errorf("count the tape files: %w", err)
	}
	if got, err := d.ReadBlock(make([]byte, MaxBlockSize)); (err == nil && got > 0) || errors.Is(err, ErrBlockTooLarge) {
		open = true
	}
	if err := d.SeekEOD(); err != nil {
		return 0, err
	}
	if open {
		if err := endOpenFile(d); err != nil {
			return 0, err
		}
		n++
	}
	return n, nil
}

// endOpenFile writes the filemark a crashed session did not write (the
// drive is at the end of the data).
func endOpenFile(d Drive) error {
	if err := d.WriteFilemarks(1); err != nil && !errors.Is(err, ErrEarlyWarning) {
		return fmt.Errorf("end the unfinished tape file: %w", err)
	}
	return nil
}

// startTape labels the loaded tape and leaves it after the label file.
func (w *Writer) startTape(barcode string, seq int) error {
	if seq < 1 || seq > maxSeq {
		return errors.New("tape: too many tapes in the set")
	}
	d := w.d
	if err := d.SetBlockSize(0); err != nil {
		return fmt.Errorf("set variable blocks: %w", err)
	}
	if err := d.Rewind(); err != nil {
		return fmt.Errorf("rewind: %w", err)
	}
	if st, err := d.Status(); err == nil && st.WriteProtect {
		return ErrWriteProtected
	}
	l := &Label{Format: FormatVersion, UUID: NewUUID(), Barcode: barcode, Pool: w.cfg.Pool, SetID: w.cfg.SetID,
		Seq: seq, BlockSize: w.cfg.BlockSize, Created: time.Now().UTC(), ConsoleID: w.cfg.ConsoleID}
	b, err := EncodeLabel(l, w.cfg.Key)
	if err != nil {
		return err
	}
	if err := d.WriteBlock(b); err != nil && !errors.Is(err, ErrEarlyWarning) {
		return fmt.Errorf("write label: %w", err)
	}
	if err := d.WriteFilemarks(1); err != nil && !errors.Is(err, ErrEarlyWarning) {
		return fmt.Errorf("write label filemark: %w", err)
	}
	w.cur = TapeInfo{Seq: seq, UUID: l.UUID, Barcode: barcode}
	w.file, w.block, w.ew, w.full = 1, 0, false, false
	return nil
}

func (w *Writer) sessionHeader(ctx context.Context, cont *Continuation) error {
	h := RecordHeader{Kind: KindSession, Session: &SessionHeader{SetID: w.cfg.SetID, Session: w.cfg.Session,
		RunID: w.cfg.RunID, Time: w.cfg.Time, Full: w.cfg.Full, Seq: w.cur.Seq, Continues: cont}}
	return w.writeRecord(ctx, h, nil)
}

// Tape returns the tape written now.
func (w *Writer) Tape() TapeInfo { return w.cur }

// Drive returns the drive written to now (another one after spanning,
// with a changer of several drives).
func (w *Writer) Drive() Drive { return w.d }

// put writes the buffer as one block and reports whether it was written.
func (w *Writer) put() (bool, error) {
	err := w.d.WriteBlock(w.buf)
	switch {
	case err == nil:
	case errors.Is(err, ErrEarlyWarning):
		w.ew = true
	case errors.Is(err, ErrEndOfMedium):
		w.ew, w.full = true, true
		return false, nil
	default:
		return false, err
	}
	w.block++
	w.cur.Bytes += int64(len(w.buf))
	return true, nil
}

// span closes the current tape and goes on with the next one.
func (w *Writer) span(ctx context.Context, cont *Continuation) error {
	// At the physical end even the filemark may not fit: the catalog has
	// the exact length of the cut part, so the tape is still readable.
	if err := w.d.WriteFilemarks(1); err != nil && !errors.Is(err, ErrEarlyWarning) && !errors.Is(err, ErrEndOfMedium) {
		return fmt.Errorf("close full tape %d: %w", w.cur.Seq, err)
	}
	w.cur.Full = true
	w.cur.NextFile = w.file + 1
	w.tapes = append(w.tapes, w.cur)
	if w.cfg.NextTape == nil {
		return fmt.Errorf("tape %d is full and no further tape can be used", w.cur.Seq)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	d, barcode, err := w.cfg.NextTape(ctx, w.cur.Seq+1)
	if err != nil {
		return fmt.Errorf("next tape: %w", err)
	}
	w.d = d
	if err := w.startTape(barcode, w.cur.Seq+1); err != nil {
		return err
	}
	return w.sessionHeader(ctx, cont)
}

// writeRecord writes one record from a block boundary, spanning tapes as
// needed, and adds the parts of objects to the catalog.
func (w *Writer) writeRecord(ctx context.Context, h RecordHeader, payload []byte) error {
	trailer := h.Kind == KindTrailer
	off := 0
	for spans := 0; ; spans++ {
		if spans > maxSeq {
			return errors.New("tape: record does not fit on any tape")
		}
		if w.full || (w.ew && !trailer && h.Kind != KindSession) {
			var cont *Continuation
			if h.Kind == KindObject {
				cont = &Continuation{Seq: w.cur.Seq, Name: h.Name, Offset: int64(off)}
			} else {
				cont = &Continuation{Seq: w.cur.Seq}
			}
			if h.Kind == KindSession {
				// The session header of the new tape is written by span.
				return w.span(ctx, cont)
			}
			if err := w.span(ctx, cont); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		ph := h
		ph.Offset = int64(off)
		if h.Kind == KindSession {
			ph.Offset = 0
		}
		head, err := encodeRecordHead(&ph)
		if err != nil {
			return err
		}
		if len(head) > len(w.buf) {
			return errors.New("tape: record header larger than a block")
		}
		start, file, block := off, w.file, w.block
		parts := 0
		done := false
		for {
			n := 0
			if parts == 0 {
				n = copy(w.buf, head)
			}
			m := copy(w.buf[n:], payload[off:])
			clear(w.buf[n+m:])
			ok, err := w.put()
			if err != nil {
				return fmt.Errorf("write to tape %d: %w", w.cur.Seq, err)
			}
			if !ok {
				break // full: this block goes to the next tape
			}
			parts++
			off += m
			if off == len(payload) {
				done = true
				break
			}
			if w.ew && !trailer {
				break
			}
		}
		if parts > 0 {
			w.records++
			w.bytes += int64(off - start)
			if h.Kind == KindObject {
				w.entries = append(w.entries, CatalogEntry{Name: h.Name, Size: h.Size, SHA256: h.SHA256,
					Offset: int64(start), Length: int64(off - start), PartSHA256: sha256Hex(payload[start:off]),
					Seq: w.cur.Seq, File: file, Block: block})
			}
		}
		if done {
			return nil
		}
	}
}

// WriteObject writes a repository object (its name and content) as a
// record.
func (w *Writer) WriteObject(ctx context.Context, name string, data []byte) error {
	if w.done {
		return errors.New("tape: session already finished")
	}
	if !ValidObjectName(name) {
		return fmt.Errorf("tape: %q is not a repository object name", name)
	}
	if len(data) > MaxObjectSize {
		return fmt.Errorf("tape: %s is too large for a record", name)
	}
	return w.writeRecord(ctx, RecordHeader{Kind: KindObject, Name: name, Size: int64(len(data)), SHA256: sha256Hex(data)}, data)
}

// Entries returns the catalog entries written so far.
func (w *Writer) Entries() []CatalogEntry { return w.entries }

// Finish writes the trailer with the session's catalog and the filemark
// that ends the session, and returns the catalog (with every tape used).
func (w *Writer) Finish(ctx context.Context) (*Catalog, []TapeInfo, error) {
	if w.done {
		return nil, nil, errors.New("tape: session already finished")
	}
	cat := &Catalog{SetID: w.cfg.SetID, Session: w.cfg.Session, Full: w.cfg.Full, Time: w.cfg.Time, Entries: w.entries}
	for _, t := range append(append([]TapeInfo{}, w.tapes...), w.cur) {
		cat.Tapes = append(cat.Tapes, TapeRef{Seq: t.Seq, UUID: t.UUID, Barcode: t.Barcode})
	}
	b, err := json.Marshal(cat)
	if err != nil {
		return nil, nil, err
	}
	if len(b) > MaxObjectSize {
		return nil, nil, errors.New("tape: session catalog too large")
	}
	if err := w.writeRecord(ctx, RecordHeader{Kind: KindTrailer, Size: int64(len(b)), SHA256: sha256Hex(b)}, b); err != nil {
		return nil, nil, err
	}
	if err := w.d.WriteFilemarks(1); err != nil && !errors.Is(err, ErrEarlyWarning) {
		return nil, nil, fmt.Errorf("end the session: %w", err)
	}
	w.done = true
	w.cur.Full = w.cur.Full || w.ew
	w.cur.NextFile = w.file + 1
	tapes := append(append([]TapeInfo{}, w.tapes...), w.cur)
	// The tape a trailer spanned to is in the console's copy.
	cat.Tapes = cat.Tapes[:0]
	for _, t := range tapes {
		cat.Tapes = append(cat.Tapes, TapeRef{Seq: t.Seq, UUID: t.UUID, Barcode: t.Barcode})
	}
	return cat, tapes, nil
}

// Abort ends a failed session: a filemark closes what was written, so the
// next session on the tape starts in a file of its own. The session has no
// trailer; nothing refers to it.
func (w *Writer) Abort() {
	if w.done {
		return
	}
	w.done = true
	_ = w.d.WriteFilemarks(1)
}

// Tapes returns the tapes this writer used so far, the current one last.
func (w *Writer) Tapes() []TapeInfo {
	cur := w.cur
	cur.NextFile = w.file + 1
	return append(append([]TapeInfo{}, w.tapes...), cur)
}

// Stats returns the records and payload bytes written so far.
func (w *Writer) Stats() (records int, bytes int64) { return w.records, w.bytes }
