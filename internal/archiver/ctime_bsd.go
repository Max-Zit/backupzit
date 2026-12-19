//go:build darwin || freebsd

package archiver

import (
	"io/fs"
	"syscall"
)

// changeTime is the status change time of a file in nanoseconds (0: not
// known), for the reuse check of prepareFile. Not for a file with more
// than one hard link: adding or removing a link changes it, and folders
// rotated with hard links (rsnapshot, Dirvish, BackupPC) would be read in
// full on every run (X10).
func changeTime(fi fs.FileInfo) int64 {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Nlink > 1 {
		return 0
	}
	return st.Ctimespec.Nano()
}
