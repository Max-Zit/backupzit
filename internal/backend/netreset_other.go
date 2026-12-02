//go:build !windows

package backend

import (
	"errors"
	"syscall"
)

// connDropped reports whether err is a connection the other side or the
// network dropped.
func connDropped(err error) bool {
	return errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNABORTED)
}
