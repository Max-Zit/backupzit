package agent

import (
	"errors"

	"golang.org/x/sys/windows"
)

// driveMissing tells whether an error means a drive or share that is not
// there: a drive letter without a disk or medium, a share name that does
// not exist (a missing path, a missing UNC server are fs.ErrNotExist).
func driveMissing(err error) bool {
	return errors.Is(err, windows.ERROR_NOT_READY) || errors.Is(err, windows.ERROR_INVALID_DRIVE) ||
		errors.Is(err, windows.ERROR_BAD_NET_NAME)
}
