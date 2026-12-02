//go:build windows

package backend

import (
	"errors"
	"syscall"
)

// Winsock reports a dropped connection with its own error numbers, which
// errors.Is(err, syscall.ECONNRESET) does not match on Windows (#120).
const (
	wsaeConnAborted syscall.Errno = 10053 // WSAECONNABORTED
	wsaeConnReset   syscall.Errno = 10054 // WSAECONNRESET
)

// connDropped reports whether err is a connection the other side or the
// network dropped.
func connDropped(err error) bool {
	var errno syscall.Errno
	return errors.As(err, &errno) && (errno == wsaeConnReset || errno == wsaeConnAborted)
}
