//go:build !windows

package server

import (
	"os"
	"syscall"
)

// matchOwnerFile gives the open file f the owner of dir (files restored as
// root for the service user). It changes the file that is open, never what
// a path leads to by then (S18).
func matchOwnerFile(f *os.File, dir string) {
	fi, err := os.Stat(dir)
	if err != nil {
		return
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		_ = f.Chown(int(st.Uid), int(st.Gid))
	}
}
