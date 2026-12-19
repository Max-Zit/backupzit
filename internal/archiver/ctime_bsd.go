//go:build darwin || freebsd

package archiver

import (
	"io/fs"
	"syscall"
)

// changeTime is the status change time of a file in nanoseconds (0: not
// known), for the reuse check of prepareFile.
func changeTime(fi fs.FileInfo) int64 {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0
	}
	return st.Ctimespec.Nano()
}
