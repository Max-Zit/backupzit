package fsutil

import (
	"errors"

	"golang.org/x/sys/unix"
)

const aclAttr = "system.posix_acl_access"

// accessList is the POSIX access control list of the folder; nil: none.
func accessList(d *Dir) ([]byte, error) {
	f, err := d.root.Open(".")
	if err != nil {
		return nil, err
	}
	defer f.Close() //nolint:errcheck // read-only handle
	buf := make([]byte, 64<<10)
	n, err := unix.Fgetxattr(int(f.Fd()), aclAttr, buf) // #nosec G115 -- a file descriptor
	if errors.Is(err, unix.ENODATA) || errors.Is(err, unix.ENOTSUP) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return buf[:n], nil
}

func setAccessList(d *Dir, list []byte) error {
	f, err := d.root.Open(".")
	if err != nil {
		return err
	}
	defer f.Close()                                      //nolint:errcheck // read-only handle
	return unix.Fsetxattr(int(f.Fd()), aclAttr, list, 0) // #nosec G115 -- a file descriptor
}
