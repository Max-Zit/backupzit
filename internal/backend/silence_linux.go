package backend

import (
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// silenceMax is how long sent data may stay without an answer of the other
// side's network stack.
const silenceMax = 3 * time.Minute

// giveUpOnSilence makes the kernel end a connection whose other side is gone
// without a word (a pulled cable, a firewall that forgot it) after
// silenceMax. While a request is on its way keepalives are not sent, and
// Linux tries to deliver it for about 15 minutes. Best effort.
func giveUpOnSilence(_, _ string, c syscall.RawConn) error {
	_ = c.Control(func(fd uintptr) {
		_ = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT, int(silenceMax/time.Millisecond)) // #nosec G115 -- a file descriptor fits an int
	})
	return nil
}
