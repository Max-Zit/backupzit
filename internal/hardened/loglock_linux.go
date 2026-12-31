package hardened

import (
	"os"
	"path/filepath"
	"syscall"
)

// lockLog holds the delete log against other processes: backupzit-repo
// undelete runs beside the service, and a sweep that goes on with the list it
// read before would delete what was just brought back. The folder itself is
// locked: a file would belong to whoever made it first.
func (s *Store) lockLog() (unlock func()) {
	d, err := os.Open(filepath.Dir(s.logPath))
	if err != nil {
		return func() {} // not there yet: nothing was deleted
	}
	for {
		err = syscall.Flock(int(d.Fd()), syscall.LOCK_EX) // #nosec G115 -- a file descriptor
		if err != syscall.EINTR {
			break
		}
	}
	return func() { _ = d.Close() } // releases the lock
}
