package main

import (
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// fixOwner gives files root made in the configuration directory (fingerprint)
// to the owner and group of that directory. It is root:backupzit-repo since
// 0.56 (so the service cannot plant links there that root would follow):
// its files stay root's and are made readable for the group, which is how
// the service reads its keys and certificate. The files are opened first and
// changed as opened; links and files with a second name are left alone.
func fixOwner(paths ...string) {
	if os.Geteuid() != 0 {
		return
	}
	for _, p := range paths {
		_ = fixOwnerOf(p)
	}
}

func fixOwnerOf(p string) error {
	d, err := os.OpenFile(filepath.Dir(p), os.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer d.Close()
	dir, err := d.Stat()
	if err != nil {
		return err
	}
	fd, err := unix.Openat(int(d.Fd()), filepath.Base(p), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0) // #nosec G115 -- a file descriptor
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), p) // #nosec G115 -- a file descriptor
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	owner, ok := dir.Sys().(*syscall.Stat_t)
	st, ok2 := fi.Sys().(*syscall.Stat_t)
	if !ok || !ok2 || !fi.Mode().IsRegular() || st.Nlink != 1 {
		return nil
	}
	if err := f.Chown(int(owner.Uid), int(owner.Gid)); err != nil {
		return err
	}
	if owner.Uid == 0 {
		return f.Chmod(0o640) // the service reads its keys and certificate through its group
	}
	return nil
}
