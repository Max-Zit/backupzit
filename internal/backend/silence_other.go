//go:build !linux

package backend

import "syscall"

// giveUpOnSilence: Windows gives up after about 20 seconds by itself.
func giveUpOnSilence(_, _ string, _ syscall.RawConn) error { return nil }
