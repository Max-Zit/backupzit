package imaging

import (
	"bytes"
	"encoding/binary"
	"os"
	"testing"
	"time"
)

// A crafted size of the compression units (2^63 clusters) made the reader of
// the $MFT's runs loop and fill the memory (0.84, I1).
func TestNTFSCraftedCompressionUnit(t *testing.T) {
	b, err := os.ReadFile(goNTFSTestImage(t))
	if err != nil {
		t.Fatal(err)
	}
	le := binary.LittleEndian
	cluster := int64(b[13]) * int64(le.Uint16(b[11:]))
	rec := b[int64(le.Uint64(b[48:]))*cluster:]
	off := int(le.Uint16(rec[20:]))
	for le.Uint32(rec[off:]) != 0x80 {
		off += int(le.Uint32(rec[off+4:]))
	}
	a := rec[off:]
	runs := int(le.Uint16(a[32:]))
	le.PutUint16(a[12:], 1) // compressed
	copy(a[runs:], []byte{0x11, 1, 4, 0x11, 1, 1, 0, 0})
	for _, exp := range []uint16{63, 64, 62, 17, 0xffff} {
		le.PutUint16(a[34:], exp)
		done := make(chan error, 1)
		go func() {
			v, err := OpenNTFS(bytes.NewReader(b))
			if err == nil {
				_, err = v.List("/")
			}
			done <- err
		}()
		select {
		case <-done: // an error or an empty folder: it ended
		case <-time.After(20 * time.Second):
			t.Fatalf("exponent %d: still reading", exp)
		}
	}
}
