package imaging

import (
	"fmt"
	"io"
)

const (
	// sectorRetry is the piece size a block is read again in once the block as
	// a whole failed: one 4 KiB sector, which most drives still deliver when a
	// larger request does not.
	sectorRetry = 4096
	// UnreadableLimit stops the copy of a partition: a disk that far damaged
	// is better taken out and read in a device that ignores bad sectors.
	UnreadableLimit = 64 << 20
)

// readTolerant fills buf from src at off. When the block cannot be read as a
// whole, it is read again in sectorRetry pieces; the pieces that fail are
// zeroed and their bytes counted in *unreadable, so the rest of the disk is
// still backed up. An error is returned only when more than UnreadableLimit
// bytes of this partition stayed unreadable.
//
// A disk with a bad sector used to fail the whole image backup; the zeros keep
// the block map intact, and the caller reports the partition with the bytes it
// could not read.
func readTolerant(src io.ReaderAt, buf []byte, off int64, unreadable *int64) error {
	if len(buf) == 0 {
		return nil
	}
	if n, err := src.ReadAt(buf, off); err == nil && n == len(buf) {
		return nil
	}
	var first error
	for i := 0; i < len(buf); i += sectorRetry {
		piece := buf[i:min(i+sectorRetry, len(buf))]
		n, err := src.ReadAt(piece, off+int64(i))
		if err == nil && n == len(piece) {
			continue
		}
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		if first == nil {
			first = err
		}
		if n < 0 {
			n = 0
		}
		if n > len(piece) {
			n = len(piece)
		}
		clear(piece[n:])
		*unreadable += int64(len(piece) - n)
	}
	if *unreadable > UnreadableLimit {
		return fmt.Errorf("%d MiB unreadable, the copy stops: %w", *unreadable>>20, first)
	}
	return nil
}

// unreadableError describes the bytes of a partition that could not be read and
// were stored as zeros, for the run's report.
func unreadableError(unreadable int64) error {
	if unreadable >= 1<<20 {
		return fmt.Errorf("%.1f MiB unreadable and stored as zeros: check the disk", float64(unreadable)/(1<<20))
	}
	if unreadable >= 1<<10 {
		return fmt.Errorf("%d KiB unreadable and stored as zeros: check the disk", unreadable>>10)
	}
	return fmt.Errorf("%d bytes unreadable and stored as zeros: check the disk", unreadable)
}
