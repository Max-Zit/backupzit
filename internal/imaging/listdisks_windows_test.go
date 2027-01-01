//go:build windows

package imaging

import (
	"errors"
	"slices"
	"testing"

	"golang.org/x/sys/windows"
)

// A disk that cannot be opened is named, so that a backup of all disks tells it;
// numbers without a disk and drives without a medium are not. Numbers above 63
// are looked at.
func TestReadDisksNamesWhatItCannotOpen(t *testing.T) {
	answers := map[int]error{0: nil, 1: openError{windows.ERROR_FILE_NOT_FOUND}, 2: openError{windows.ERROR_SHARING_VIOLATION}, 3: openError{windows.ERROR_NOT_READY}, 4: errNoMedia, 70: nil, 71: windows.ERROR_CRC}
	read := func(n int) (Disk, error) { return Disk{Number: n}, answers[n] }
	disks, left, err := readDisks([]int{0, 1, 2, 3, 4, 70, 71}, read)
	if err != nil || len(disks) != 2 || disks[1].Number != 70 {
		t.Fatalf("disks %+v, %v", disks, err)
	}
	if len(left) != 2 || left[1].number != 71 || left[0].number != 2 || !errors.Is(left[0].err, windows.ERROR_SHARING_VIOLATION) {
		t.Errorf("not opened: %+v", left)
	}
	for _, e := range []error{windows.ERROR_CRC, openError{windows.ERROR_ACCESS_DENIED}} {
		answers[2] = e
		if _, _, err := readDisks([]int{0, 2}, read); err == nil {
			t.Errorf("%v does not stop the list", e)
		}
	}
}

func TestDriveNumbers(t *testing.T) {
	l := driveNumbers()
	if len(l) < 64 || l[63] != 63 || !slices.IsSorted(l) {
		t.Errorf("%v", l)
	}
	buf := make([]uint16, 1<<16)
	if _, err := windows.QueryDosDevice(nil, &buf[0], uint32(len(buf))); err != nil && !errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) {
		t.Errorf("the list of devices: %v", err)
	}
}
