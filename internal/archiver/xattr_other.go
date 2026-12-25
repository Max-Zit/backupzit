//go:build !windows && !darwin

package archiver

import "golang.org/x/sys/unix"

const errNoAttr = unix.ENODATA
