package hardened

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

const openNoFollow = unix.O_NOFOLLOW | unix.O_NONBLOCK

// writeFileIn writes the file name in dir, synced to disk: a new file under a
// random name that then takes the place of the old one. As root the file gets
// the owner and group of dir, and in a folder of root's (the configuration)
// the group may read it. With followDir dir itself may be a link.
func writeFileIn(dir string, followDir bool, name string, data []byte, mode os.FileMode) error {
	flags := os.O_RDONLY | unix.O_DIRECTORY
	if !followDir {
		flags |= unix.O_NOFOLLOW
	}
	d, err := os.OpenFile(dir, flags, 0) // #nosec G304 -- the repository's own folders
	if err != nil {
		return err
	}
	defer d.Close()
	dfd := int(d.Fd()) // #nosec G115 -- a file descriptor
	f, tmp, err := createIn(dfd, dir)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = ownerOfDir(d, f, mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		if err = unix.Renameat(dfd, tmp, dfd, name); err != nil {
			err = &os.PathError{Op: "rename", Path: filepath.Join(dir, name), Err: err}
		}
	}
	if err != nil {
		_ = unix.Unlinkat(dfd, tmp, 0)
		return err
	}
	return d.Sync()
}

func createIn(dfd int, dir string) (*os.File, string, error) {
	for try := 0; ; try++ {
		tmp, err := tempName()
		if err != nil {
			return nil, "", err
		}
		fd, err := unix.Openat(dfd, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
		if err == nil {
			return os.NewFile(uintptr(fd), filepath.Join(dir, tmp)), tmp, nil // #nosec G115 -- a file descriptor
		}
		if try >= 10 || !errors.Is(err, unix.EEXIST) && !errors.Is(err, unix.EINTR) {
			return nil, "", &os.PathError{Op: "create", Path: filepath.Join(dir, tmp), Err: err}
		}
	}
}

// ownerOfDir sets the mode of the new file f and, as root, the owner and group
// of the folder d.
func ownerOfDir(d, f *os.File, mode os.FileMode) error {
	if os.Geteuid() == 0 {
		fi, err := d.Stat()
		if err != nil {
			return err
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			if err := f.Chown(int(st.Uid), int(st.Gid)); err != nil {
				return err
			}
			if st.Uid == 0 {
				mode |= 0o040 // the service reads its keys and certificate through its group
			}
		}
	}
	return f.Chmod(mode)
}

// makeMetaDir creates the folder of the store's own files below root. A
// command run as root before the service first ran (status) gives it to the
// owner of root, or the service could not write there later.
func makeMetaDir(root, name string) error {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	dir := filepath.Join(root, name)
	if err := os.Mkdir(dir, 0o700); errors.Is(err, os.ErrExist) {
		return nil
	} else if err != nil {
		return err
	}
	if os.Geteuid() != 0 {
		return nil
	}
	fi, err := os.Stat(root)
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	d, err := os.OpenFile(dir, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0) // #nosec G304 -- the repository's own folder
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Chown(int(st.Uid), int(st.Gid))
}
