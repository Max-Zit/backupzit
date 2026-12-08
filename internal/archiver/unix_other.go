//go:build !windows

package archiver

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"strconv"
	"sync"
	"syscall"

	"github.com/max-zit/backupzit/internal/repo"
	"golang.org/x/sys/unix"
)

var (
	nameMu     sync.Mutex
	userNames  = map[uint32]string{}
	groupNames = map[uint32]string{}
)

func userName(uid uint32) string {
	nameMu.Lock()
	defer nameMu.Unlock()
	if n, ok := userNames[uid]; ok {
		return n
	}
	n := ""
	if u, err := user.LookupId(strconv.FormatUint(uint64(uid), 10)); err == nil {
		n = u.Username
	}
	userNames[uid] = n
	return n
}

func groupName(gid uint32) string {
	nameMu.Lock()
	defer nameMu.Unlock()
	if n, ok := groupNames[gid]; ok {
		return n
	}
	n := ""
	if g, err := user.LookupGroupId(strconv.FormatUint(uint64(gid), 10)); err == nil {
		n = g.Name
	}
	groupNames[gid] = n
	return n
}

// unixMeta reads owner, device number, hard link identity, extended
// attributes and, on macOS, file flags and creation time of p.
func unixMeta(p string, fi fs.FileInfo) *repo.UnixMeta {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	m := &repo.UnixMeta{UID: st.Uid, GID: st.Gid, User: userName(st.Uid), Group: groupName(st.Gid)}
	if fi.Mode()&fs.ModeDevice != 0 {
		m.Rdev = uint64(st.Rdev) // #nosec G115 -- a device number is an identifier (int32 on macOS): its bits are kept, not its value
		m.Char = fi.Mode()&fs.ModeCharDevice != 0
	}
	if fi.Mode().IsRegular() && st.Nlink > 1 {
		m.LinkKey = fmt.Sprintf("%d:%d", st.Dev, st.Ino)
	}
	m.Xattrs = readXattrs(p)
	statExtra(m, st)
	return m
}

func readXattrs(p string) map[string][]byte {
	size, err := unix.Llistxattr(p, nil)
	if err != nil || size <= 0 {
		return nil
	}
	buf := make([]byte, size)
	size, err = unix.Llistxattr(p, buf)
	if err != nil {
		return nil
	}
	out := map[string][]byte{}
	start := 0
	for i := 0; i < size; i++ {
		if buf[i] != 0 {
			continue
		}
		name := string(buf[start:i])
		start = i + 1
		if name == "" {
			continue
		}
		vs, err := unix.Lgetxattr(p, name, nil)
		if err != nil || vs < 0 {
			continue
		}
		val := make([]byte, vs)
		if vs > 0 {
			if vs, err = unix.Lgetxattr(p, name, val); err != nil {
				continue
			}
		}
		out[name] = val[:vs]
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// deviceOf returns the file system device of fi.
func deviceOf(fi fs.FileInfo) (uint64, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(st.Dev), true // #nosec G115 -- a device number is an identifier (int32 on macOS), only compared for equality
}

// openFile opens a file to back up without following a link in its last
// element and without blocking on a FIFO: the walk saw a regular file, but
// a local user may have swapped it for a link to /etc/shadow (or a FIFO)
// before a reader got to it (0.70 review A1).
func openFile(p string) (*os.File, error) {
	return os.OpenFile(p, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0) // #nosec G304 -- a file the job backs up
}

// pinWalked: the walk's Lstat already holds device and inode.
func pinWalked(_ string, _ bool, fi fs.FileInfo) fs.FileInfo { return fi }

// sameAsWalked checks that the opened file is the regular file the walk
// saw (same device and inode).
func sameAsWalked(f *os.File, walked fs.FileInfo) error {
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || !os.SameFile(st, walked) {
		return errChangedWhileRead
	}
	return nil
}

// errChangedWhileRead: the file was replaced (by a link, a FIFO or another
// file) between the walk and the read; only this file fails.
var errChangedWhileRead = errors.New("the file was replaced between listing and reading it (by a link or another file); not backed up")
