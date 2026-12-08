package imaging

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"syscall"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

const (
	// sectorRetry is the piece size a block is read again in once the block
	// as a whole failed, when the disk's sector size is not known: one 4 KiB
	// sector, which most drives still deliver when a larger request does not.
	sectorRetry = 4096
	// UnreadableLimit stops the image backup: a disk that far damaged is
	// better taken out and read in a device that ignores bad sectors.
	UnreadableLimit = 64 << 20
	// failedSectorsPerBlock: after that many sectors of one block failed,
	// the rest of the block is not tried and stored as zeros. A damaged
	// area is usually larger than a sector, and every failed read can take
	// the drive seconds of its own retries.
	failedSectorsPerBlock = 8
	// maxFailedReads and maxBadReadTime stop the backup when the disk keeps
	// failing: a dying disk must not keep the backup busy for days.
	maxFailedReads = 1024
	maxBadReadTime = 30 * time.Minute
)

// isMediaError tells whether a read failed because the disk could not
// deliver the data (a bad sector): only then is it read again in sectors
// and the rest stored as zeros. Every other error (the disk gone, access
// denied, a short read at the end) still fails the backup.
func isMediaError(err error) bool {
	var errno syscall.Errno
	return errors.As(err, &errno) && slices.Contains(mediaErrnos, errno)
}

// badReads tracks, for one image backup, the reads the disks failed: the
// limits are for the whole backup, not per partition.
type badReads struct {
	sector int              // retry piece size, the disk's sector size
	now    func() time.Time // the clock (tests)
	failed int              // sector reads that failed
	spent  time.Duration    // time spent on blocks that failed
	bytes  uint64           // bytes stored as zeros
}

func newBadReads(sectorSize uint32) *badReads {
	b := &badReads{now: time.Now}
	b.setSector(sectorSize)
	return b
}

// setSector sets the retry piece size for the next disk; a size that does
// not divide a block falls back to sectorRetry.
func (b *badReads) setSector(sectorSize uint32) {
	b.sector = sectorRetry
	if sectorSize >= 512 && sectorSize <= BlockSize && BlockSize%sectorSize == 0 {
		b.sector = int(sectorSize)
	}
}

// read fills buf from src at off (an offset in the partition of pi). When
// the block cannot be read as a whole because of a media error, it is read
// again sector by sector; sectors that fail with a media error are zeroed
// and recorded in pi, and after failedSectorsPerBlock of them the rest of
// the block too. An error is returned for any other error, and when the
// backup as a whole read too much that failed (UnreadableLimit,
// maxFailedReads, maxBadReadTime).
func (b *badReads) read(src io.ReaderAt, buf []byte, off int64, pi *repo.PartitionImage) error {
	if len(buf) == 0 {
		return nil
	}
	start := b.now()
	n, err := src.ReadAt(buf, off)
	if err == nil && n == len(buf) {
		return nil
	}
	if err == nil {
		err = io.ErrUnexpectedEOF
	}
	if !isMediaError(err) {
		return err
	}
	defer func() { b.spent += b.now().Sub(start) }()
	failedHere := 0
	for i := 0; i < len(buf); i += b.sector {
		piece := buf[i:min(i+b.sector, len(buf))]
		if failedHere >= failedSectorsPerBlock {
			// Too many in this block: the rest is not tried.
			clear(buf[i:])
			b.record(pi, off+int64(i), len(buf)-i)
			break
		}
		n, err := src.ReadAt(piece, off+int64(i))
		if err == nil && n == len(piece) {
			continue
		}
		if err == nil || !isMediaError(err) {
			if err == nil {
				err = io.ErrUnexpectedEOF
			}
			return err
		}
		n = max(0, min(n, len(piece)))
		clear(piece[n:])
		b.record(pi, off+int64(i+n), len(piece)-n)
		failedHere++
		b.failed++
		if lerr := b.overLimit(b.spent + b.now().Sub(start)); lerr != nil {
			return fmt.Errorf("%w (last error: %v)", lerr, err)
		}
	}
	if lerr := b.overLimit(b.spent + b.now().Sub(start)); lerr != nil {
		return lerr
	}
	return nil
}

// overLimit returns the error that stops the backup once the disk failed
// too much, spent counting the time of the current block too.
func (b *badReads) overLimit(spent time.Duration) error {
	if b.bytes > UnreadableLimit || b.failed > maxFailedReads || spent > maxBadReadTime {
		return fmt.Errorf("the disk keeps failing reads (%s unreadable in %d failed reads, %s spent on them): the backup stops; replace the disk, or copy it with a tool that skips bad sectors and back up the copy",
			sizeText(b.bytes), b.failed, spent.Round(time.Second))
	}
	return nil
}

// record adds n bytes at off (in the partition) that are stored as zeros.
func (b *badReads) record(pi *repo.PartitionImage, off int64, n int) {
	if n <= 0 {
		return
	}
	b.bytes += uint64(n)
	pi.UnreadableBytes += uint64(n)
	o := uint64(off) // #nosec G115 -- offsets in a partition are not negative
	if k := len(pi.UnreadableRanges); k > 0 {
		if last := &pi.UnreadableRanges[k-1]; last.Offset+last.Length == o {
			last.Length += uint64(n)
			return
		}
	}
	pi.UnreadableCount++
	if len(pi.UnreadableRanges) < repo.MaxUnreadableRanges {
		pi.UnreadableRanges = append(pi.UnreadableRanges, repo.ByteRange{Offset: o, Length: uint64(n)})
	}
}

// unreadableError describes the bytes of a partition that could not be read
// and were stored as zeros, for the run's report.
func unreadableError(pi *repo.PartitionImage) error {
	places := "1 place"
	if pi.UnreadableCount != 1 {
		places = fmt.Sprintf("%d places", pi.UnreadableCount)
	}
	return fmt.Errorf("%s unreadable in %s (bad sectors), stored as zeros: files there are damaged in this backup; check the disk", sizeText(pi.UnreadableBytes), places)
}
