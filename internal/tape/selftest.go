package tape

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"time"
)

// SelfTestOptions configure SelfTest.
type SelfTestOptions struct {
	BlockSize  int
	Objects    int // per session (0: 4)
	ObjectSize int // bytes (0: 8 MiB)
	Log        func(msg string, args ...any)
}

// SelfTestReport is what SelfTest measured.
type SelfTestReport struct {
	Records      int
	Written      int64
	WriteSeconds float64
	ReadSeconds  float64
	Density      int
	Serial       string
}

// SelfTest writes a throw-away tape set of two sessions on the loaded tape
// (overwriting it), reads every object back by its catalog position in
// reverse order, checks the bytes and the trailer, and finally leaves a
// label without a set or pool on the tape, so it counts as blank again.
func SelfTest(ctx context.Context, d Drive, o SelfTestOptions) (*SelfTestReport, error) {
	if o.BlockSize == 0 {
		o.BlockSize = DefaultBlockSize
	}
	if o.Objects <= 0 {
		o.Objects = 4
	}
	if o.ObjectSize <= 0 {
		o.ObjectSize = 8 << 20
	}
	if o.ObjectSize > 256<<20 || o.Objects > 1000 {
		return nil, errors.New("selftest: at most 1000 objects of 256 MiB")
	}
	logf := func(msg string, args ...any) {
		if o.Log != nil {
			o.Log(msg, args...)
		}
	}
	rep := &SelfTestReport{}
	if st, err := d.Status(); err != nil {
		return nil, err
	} else if !st.Online {
		return nil, ErrNoTape
	} else {
		rep.Density = st.Density
	}
	if s, ok := d.(Serialer); ok {
		rep.Serial, _ = s.SerialNumber()
	}
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	set := NewUUID()
	cfg := WriterConfig{BlockSize: o.BlockSize, Pool: "selftest", SetID: set, Key: key, Session: 1, Full: true}
	data := map[string][]byte{}
	write := func(w *Writer, n int) error {
		for range n {
			b := make([]byte, o.ObjectSize)
			_, _ = rand.Read(b)
			h := sha256Hex(b)
			name := "data/" + h[:2] + "/" + h
			data[name] = b
			if err := w.WriteObject(ctx, name, b); err != nil {
				return err
			}
			rep.Written += int64(len(b))
		}
		return nil
	}
	start := time.Now()
	logf("selftest: writing session 1", "objects", o.Objects, "object_size", o.ObjectSize, "block_size", o.BlockSize)
	w, err := NewTapeWriter(ctx, cfg, d, "", 1)
	if err != nil {
		return nil, fmt.Errorf("start: %w", err)
	}
	if err := write(w, o.Objects); err != nil {
		w.Abort()
		return nil, fmt.Errorf("write session 1: %w", err)
	}
	cat1, _, err := w.Finish(ctx)
	if err != nil {
		return nil, fmt.Errorf("finish session 1: %w", err)
	}
	logf("selftest: appending session 2")
	lb, block, err := ReadLabel(d)
	if err != nil {
		return nil, fmt.Errorf("read the label back: %w", err)
	}
	if _, err := VerifyLabel(block, key); err != nil {
		return nil, fmt.Errorf("verify the label: %w", err)
	}
	cfg.Session, cfg.Full = 2, false
	w, err = AppendWriter(ctx, cfg, d, lb)
	if err != nil {
		return nil, fmt.Errorf("append: %w", err)
	}
	if err := write(w, max(o.Objects/2, 1)); err != nil {
		w.Abort()
		return nil, fmt.Errorf("write session 2: %w", err)
	}
	cat2, _, err := w.Finish(ctx)
	if err != nil {
		return nil, fmt.Errorf("finish session 2: %w", err)
	}
	rep.WriteSeconds = time.Since(start).Seconds()

	start = time.Now()
	entries := append(append([]CatalogEntry{}, cat1.Entries...), cat2.Entries...)
	r := NewReader(d, lb)
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		var got []byte
		if err := r.ReadPart(ctx, e, func(p []byte) error { got = append(got, p...); return nil }); err != nil {
			return nil, fmt.Errorf("read back %s: %w", e.Name, err)
		}
		if !bytes.Equal(got, data[e.Name]) {
			return nil, fmt.Errorf("read back %s: the bytes differ", e.Name)
		}
		rep.Records++
	}
	for file, want := range map[int]int{1: len(cat1.Entries), 2: len(cat2.Entries)} {
		objects, trailer := 0, false
		err := r.ScanFile(ctx, file, func(h *RecordHeader) bool { return h.Kind == KindTrailer }, func(rec *ScannedRecord) error {
			switch rec.Header.Kind {
			case KindObject:
				objects++
			case KindTrailer:
				c, err := DecodeCatalog(rec.Payload)
				if err != nil {
					return err
				}
				trailer = len(c.Entries) == want
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("scan session %d: %w", file, err)
		}
		if objects != want || !trailer {
			return nil, fmt.Errorf("scan session %d: %d records, trailer ok %v", file, objects, trailer)
		}
	}
	rep.ReadSeconds = time.Since(start).Seconds()
	logf("selftest: leaving a blank label on the tape")
	if _, err := LabelBlank(d, "", "", o.BlockSize, true); err != nil {
		return nil, fmt.Errorf("relabel: %w", err)
	}
	return rep, nil
}
