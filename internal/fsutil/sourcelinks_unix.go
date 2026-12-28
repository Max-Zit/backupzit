//go:build !windows

package fsutil

import (
	"io/fs"
	"os"
	"syscall"
)

func sourceLinkTarget(p string) (string, bool, error) {
	t, err := os.Readlink(p)
	return t, err == nil, err
}

func mountedVolume(string) bool { return false }

// ownLink tells whether the link at p may be followed to target: it is root's
// (one name only: not a link of root's moved there under another name), or the
// target belongs to the link's owner.
func ownLink(p string, fi fs.FileInfo, target string) (bool, error) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return false, nil
	}
	if TrustedLink(p, fi) {
		return st.Nlink == 1, nil
	}
	ti, err := os.Stat(target)
	if err != nil {
		return false, err
	}
	ts, ok := ti.Sys().(*syscall.Stat_t)
	return ok && ts.Uid == st.Uid, nil
}
