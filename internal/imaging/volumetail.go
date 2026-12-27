package imaging

import "io"

// volumeThenDisk reads a partition from its volume (a shadow copy) as far as
// the volume goes, and what lies behind it from the disk. The data partition
// of a dynamic disk is longer than the volume in it, and can hold more than
// one; a read behind the end of the volume fails with "The parameter is
// incorrect" (#210).
type volumeThenDisk struct {
	vol    io.ReaderAt
	volLen int64       // bytes the volume holds
	disk   io.ReaderAt // the partition on the disk, from its first byte
}

func (v *volumeThenDisk) ReadAt(b []byte, off int64) (int, error) {
	if off >= v.volLen {
		return v.disk.ReadAt(b, off)
	}
	head := b[:min(int64(len(b)), v.volLen-off)]
	n, err := v.vol.ReadAt(head, off)
	if n < len(head) {
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		return n, err
	}
	if len(head) == len(b) {
		return n, nil
	}
	m, err := v.disk.ReadAt(b[n:], off+int64(n))
	return n + m, err
}
