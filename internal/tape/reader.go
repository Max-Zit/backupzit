package tape

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
)

// ReadLabel rewinds and reads the label block of the loaded tape. It
// returns ErrBlank for a blank tape and ErrNotLabel for a tape that holds
// something else. The tape is left after the label block.
func ReadLabel(d Drive) (*Label, []byte, error) {
	if err := d.SetBlockSize(0); err != nil {
		return nil, nil, fmt.Errorf("set variable blocks: %w", err)
	}
	if err := d.Rewind(); err != nil {
		return nil, nil, fmt.Errorf("rewind: %w", err)
	}
	// The st driver refuses reads into a buffer larger than it can map
	// (often 1 MiB fails while 256 KiB works): try smaller buffers.
	var n int
	var err error
	var buf []byte
	for size := MaxBlockSize; size >= 64<<10; size /= 2 {
		buf = make([]byte, size)
		n, err = d.ReadBlock(buf)
		if err == nil || !retrySmaller(err) {
			break
		}
		if rerr := d.Rewind(); rerr != nil {
			return nil, nil, fmt.Errorf("rewind: %w", rerr)
		}
	}
	switch {
	case errors.Is(err, ErrBlank):
		return nil, nil, ErrBlank
	case errors.Is(err, io.EOF):
		// A filemark first: an erased tape ("mt rewind && mt weof") holds
		// only filemarks before the end of the recorded data and counts as
		// blank; anything else after them is not ours.
		if onlyFilemarks(d, buf) {
			return nil, nil, ErrBlank
		}
		return nil, nil, ErrNotLabel
	case errors.Is(err, ErrBlockTooLarge):
		return nil, nil, ErrNotLabel
	case err != nil:
		return nil, nil, fmt.Errorf("read the label: %w", err)
	}
	block := buf[:n]
	l, err := DecodeLabel(block)
	if err != nil {
		return nil, nil, err
	}
	return l, block, nil
}

// Reader reads records of one tape whose label was read and verified.
type Reader struct {
	d     Drive
	label *Label
	buf   []byte
	// file and block are the position; known is false after an error.
	file  int
	block int64
	known bool
}

// NewReader returns a reader for the tape in d with label l (read and
// verified by the caller). The first read rewinds.
func NewReader(d Drive, l *Label) *Reader {
	return &Reader{d: d, label: l, buf: make([]byte, l.BlockSize)}
}

// Label returns the tape's label.
func (r *Reader) Label() *Label { return r.label }

// maxSpace is the most blocks or files one space operation moves (the
// Linux driver takes a 32-bit count).
const maxSpace = 1 << 30

func (r *Reader) seek(file int, block int64) error {
	if file < 0 || file > maxFile || block < 0 {
		return errors.New("tape: bad position")
	}
	if !r.known || file < r.file || (file == r.file && block < r.block) {
		if err := r.d.Rewind(); err != nil {
			r.known = false
			return fmt.Errorf("rewind: %w", err)
		}
		r.file, r.block, r.known = 0, 0, true
	}
	if file > r.file {
		if err := r.d.SpaceFiles(file - r.file); err != nil {
			r.known = false
			return fmt.Errorf("go to tape file %d: %w", file, err)
		}
		r.file, r.block = file, 0
	}
	for block > r.block {
		n := min(block-r.block, maxSpace)
		if err := r.d.SpaceBlocks(int(n)); err != nil {
			r.known = false
			return fmt.Errorf("go to block %d of tape file %d: %w", block, file, err)
		}
		r.block += n
	}
	return nil
}

// readBlock reads the next block; at a filemark it returns io.EOF.
func (r *Reader) readBlock() ([]byte, error) {
	n, err := r.d.ReadBlock(r.buf)
	if errors.Is(err, io.EOF) {
		r.file, r.block = r.file+1, 0
		return nil, io.EOF
	}
	if err != nil {
		r.known = false
		if errors.Is(err, ErrBlockTooLarge) {
			return nil, fmt.Errorf("%w: a block larger than the tape's block size", ErrBadRecord)
		}
		return nil, err
	}
	r.block++
	if n != len(r.buf) {
		return nil, fmt.Errorf("%w: a block of %d bytes, the tape's blocks have %d", ErrBadRecord, n, len(r.buf))
	}
	return r.buf, nil
}

// ReadPart reads the part e of an object (a catalog entry of this tape)
// and passes its bytes to sink in order. The part's SHA-256 is checked;
// the caller checks the whole object's once all parts are read.
func (r *Reader) ReadPart(ctx context.Context, e CatalogEntry, sink func([]byte) error) error {
	if err := e.validate(); err != nil {
		return err
	}
	if e.Seq != r.label.Seq {
		return fmt.Errorf("tape: %s is on tape %d of the set, this is tape %d", e.Name, e.Seq, r.label.Seq)
	}
	if err := r.seek(e.File, e.Block); err != nil {
		return err
	}
	block, err := r.readBlock()
	if err != nil {
		return fmt.Errorf("read %s: %w", e.Name, err)
	}
	h, n, err := DecodeRecordHead(block)
	if err != nil {
		return fmt.Errorf("read %s: %w", e.Name, err)
	}
	if h.Kind != KindObject || h.Name != e.Name || h.Size != e.Size || h.SHA256 != e.SHA256 || h.Offset != e.Offset {
		return fmt.Errorf("read %s: %w: the record at its catalog position is another one", e.Name, ErrBadRecord)
	}
	hash := sha256.New()
	need := e.Length
	take := func(p []byte) error {
		k := min(int64(len(p)), need)
		hash.Write(p[:k])
		need -= k
		return sink(p[:k])
	}
	if err := take(block[n:]); err != nil {
		return err
	}
	for need > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		block, err := r.readBlock()
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("read %s: %w: the part ends %d bytes early", e.Name, ErrBadRecord, need)
		}
		if err != nil {
			return fmt.Errorf("read %s: %w", e.Name, err)
		}
		if err := take(block); err != nil {
			return err
		}
	}
	if got := hex.EncodeToString(hash.Sum(nil)); got != e.PartSHA256 {
		return fmt.Errorf("read %s: checksum mismatch (damaged data on tape %d, file %d, block %d)", e.Name, e.Seq, e.File, e.Block)
	}
	return nil
}

// ScannedRecord is a record found by ScanFile.
type ScannedRecord struct {
	Header *RecordHeader
	// Entry is where the record's part is and how long it is; for objects
	// and trailers its PartSHA256 is computed from what was read.
	Entry CatalogEntry
	// Cut: the part ends at the tape's end (continued on the next tape).
	Cut bool
	// Payload is set when the keep function asked for it.
	Payload []byte
}

// ScanFile reads the records of tape file file (a session) in order and
// calls fn for each one. keep decides whose payload is kept in memory
// (bounded by MaxObjectSize per record); others are only hashed.
func (r *Reader) ScanFile(ctx context.Context, file int, keep func(*RecordHeader) bool, fn func(*ScannedRecord) error) error {
	if file < 1 {
		return errors.New("tape: sessions start at file 1")
	}
	if err := r.seek(file, 0); err != nil {
		return err
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		startBlock := r.block
		block, err := r.readBlock()
		if errors.Is(err, io.EOF) {
			return nil // the end of the session file
		}
		if err != nil {
			return err
		}
		h, n, err := DecodeRecordHead(block)
		if err != nil {
			return fmt.Errorf("tape file %d, block %d: %w", file, startBlock, err)
		}
		rec := &ScannedRecord{Header: h, Entry: CatalogEntry{Name: h.Name, Size: h.Size, SHA256: h.SHA256, Offset: h.Offset,
			Seq: r.label.Seq, File: file, Block: startBlock}}
		want := h.Kind != KindSession && keep != nil && keep(h)
		hash := sha256.New()
		need := h.Size - h.Offset
		add := func(p []byte) {
			k := min(int64(len(p)), need)
			hash.Write(p[:k])
			need -= k
			rec.Entry.Length += k
			if want {
				rec.Payload = append(rec.Payload, p[:k]...)
			}
		}
		add(block[n:])
		end := false
		for need > 0 {
			block, err := r.readBlock()
			if errors.Is(err, io.EOF) {
				rec.Cut, end = true, true
				break
			}
			if err != nil {
				return err
			}
			add(block)
		}
		rec.Entry.PartSHA256 = hex.EncodeToString(hash.Sum(nil))
		if err := fn(rec); err != nil {
			return err
		}
		if end {
			return nil
		}
	}
}

// retrySmaller reports whether a read failed only because the buffer was
// larger than the driver can use.
func retrySmaller(err error) bool { return errors.Is(err, ErrBufferTooLarge) }

// maxEraseFilemarks is how many filemarks an erased tape may hold before
// the end of the recorded data and still count as blank.
const maxEraseFilemarks = 4

// onlyFilemarks tells whether the tape, positioned after its first
// filemark, holds nothing but up to maxEraseFilemarks filemarks before the
// end of the recorded data. It rewinds again before it returns.
func onlyFilemarks(d Drive, buf []byte) bool {
	defer func() { _ = d.Rewind() }()
	for i := 1; i < maxEraseFilemarks; i++ {
		_, err := d.ReadBlock(buf)
		switch {
		case errors.Is(err, ErrBlank):
			return true
		case errors.Is(err, io.EOF):
			continue
		default:
			return false // data (or an error): not an erased tape
		}
	}
	return false
}
