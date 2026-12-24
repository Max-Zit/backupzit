//go:build !windows

package stagedir

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
)

// lockedWhileRemoving: an open file does not keep its folder from removal.
const lockedWhileRemoving = true

// tryLock locks f until it is closed; programs the agent starts do not
// inherit it (Go opens files close-on-exec).
func tryLock(f *os.File) error {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) // #nosec G115 -- a file descriptor
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return errBusy
	}
	return err
}

func alive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// inUse tells whether a process has a file below dir open or works in it,
// as far as /proc shows (Linux; elsewhere only the age tells).
func inUse(dir string) bool {
	if runtime.GOOS != "linux" {
		return false
	}
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return true
	}
	links, err := filepath.Glob("/proc/[0-9]*/fd/*")
	if err != nil || len(links) == 0 {
		return true // no /proc: not known
	}
	cwds, _ := filepath.Glob("/proc/[0-9]*/cwd")
	for _, l := range append(links, cwds...) {
		if to, err := os.Readlink(l); err == nil && (to == dir || strings.HasPrefix(to, dir+"/")) {
			return true
		}
	}
	return false
}
