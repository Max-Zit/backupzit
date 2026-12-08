//go:build windows

package imaging

import (
	"syscall"

	"golang.org/x/sys/windows"
)

// mediaErrnos are the errors of a read the disk could not deliver: a CRC
// error, a sector not found, a read fault, an I/O device error (#141).
var mediaErrnos = []syscall.Errno{windows.ERROR_CRC, windows.ERROR_SECTOR_NOT_FOUND, windows.ERROR_READ_FAULT, windows.ERROR_IO_DEVICE}
