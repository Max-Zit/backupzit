//go:build !windows

package archiver

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"strconv"
	"strings"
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
func unixMeta(p string, fi fs.FileInfo) (*repo.UnixMeta, error) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, nil
	}
	m := &repo.UnixMeta{UID: st.Uid, GID: st.Gid, User: userName(st.Uid), Group: groupName(st.Gid)}
	if fi.Mode()&fs.ModeDevice != 0 {
		m.Rdev = uint64(st.Rdev) // #nosec G115 -- a device number is an identifier (int32 on macOS): its bits are kept, not its value
		m.Char = fi.Mode()&fs.ModeCharDevice != 0
	}
	if fi.Mode().IsRegular() && st.Nlink > 1 {
		m.LinkKey = fmt.Sprintf("%d:%d", st.Dev, st.Ino)
	}
	var err error
	m.Xattrs, err = readXattrs(p)
	statExtra(m, st)
	return m, err
}

// readXattrs reads the extended attributes of p (also its ACLs). The error
// tells that the system could not read one it has (a disk error, one that
// keeps changing); what the file system does not support, what is gone and
// what this user may not see is no error.
func readXattrs(p string) (map[string][]byte, error) {
	list, err := readXattr(func(buf []byte) (int, error) { return unix.Llistxattr(p, buf) })
	if err != nil {
		return nil, xattrProblem("list", err)
	}
	out := map[string][]byte{}
	var first error
	for _, name := range strings.Split(string(list), "\x00") {
		if name == "" {
			continue
		}
		val, err := readXattr(func(buf []byte) (int, error) { return unix.Lgetxattr(p, name, buf) })
		if err != nil {
			if err = xattrProblem(name, err); first == nil {
				first = err
			}
			continue
		}
		out[name] = val
	}
	if len(out) == 0 {
		return nil, first
	}
	return out, first
}

// readXattr calls get for the size, then for the value; again when the
// value grew in between.
func readXattr(get func([]byte) (int, error)) ([]byte, error) {
	for try := 0; ; try++ {
		size, err := get(nil)
		if err != nil || size <= 0 {
			return []byte{}, err
		}
		buf := make([]byte, size)
		n, err := get(buf)
		if errors.Is(err, unix.ERANGE) && try < 3 {
			continue
		}
		if err != nil {
			return nil, err
		}
		return buf[:n], nil
	}
}

// xattrProblem is nil for the errors that are normal.
func xattrProblem(name string, err error) error {
	for _, e := range []error{unix.ENOTSUP, unix.EOPNOTSUPP, unix.ENODATA, errNoAttr, unix.ENOENT, unix.ENOTDIR, unix.ENOSYS, unix.EINVAL, unix.EPERM, unix.EACCES} {
		if errors.Is(err, e) {
			return nil
		}
	}
	return fmt.Errorf("%s: %w", name, err)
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
