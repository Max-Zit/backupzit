//go:build !windows

package imaging

import "syscall"

// mediaErrnos are the errors of a read the disk could not deliver (#141):
// EIO. Image backups run on Windows; this keeps the shared code and its
// tests the same on every system.
var mediaErrnos = []syscall.Errno{syscall.EIO}
