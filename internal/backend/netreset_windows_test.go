//go:build windows

package backend

import (
	"context"
	"fmt"
	"net"
	"os"
	"syscall"
	"testing"
)

// #120: a connection reset on Windows (WSAECONNRESET, WSAECONNABORTED) is
// transient like ECONNRESET on Linux, also wrapped the way a ranged read
// reports it.
func TestTransientS3WindowsReset(t *testing.T) {
	ctx := context.Background()
	for _, errno := range []syscall.Errno{10054, 10053} {
		op := &net.OpError{Op: "read", Net: "tcp", Err: &os.SyscallError{Syscall: "wsarecv", Err: errno}}
		err := fmt.Errorf("read data/b5/b535@16025845+416669: %w", op)
		if !transientS3(ctx, err) {
			t.Errorf("errno %d not transient: %v", errno, err)
		}
	}
	if transientS3(ctx, &net.OpError{Op: "read", Net: "tcp", Err: &os.SyscallError{Syscall: "wsarecv", Err: syscall.Errno(10013)}}) {
		t.Error("access denied (10013) counted as transient")
	}
}
