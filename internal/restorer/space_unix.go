//go:build !windows

package restorer

import (
	"path/filepath"
	"strconv"

	"golang.org/x/sys/unix"
)

// volumeKey identifies the file system of the existing path p (its device).
func volumeKey(p string) (string, error) {
	var st unix.Stat_t
	if err := unix.Stat(p, &st); err != nil {
		return "", err
	}
	return strconv.FormatUint(uint64(st.Dev), 10), nil // #nosec G115 -- a device number
}

// volumeName is the mount point of the file system that holds p: the
// highest folder above it on the same device.
func volumeName(p string) string {
	var st unix.Stat_t
	if err := unix.Stat(p, &st); err != nil {
		return p
	}
	name := p
	for {
		parent := filepath.Dir(name)
		var ps unix.Stat_t
		if parent == name || unix.Stat(parent, &ps) != nil || ps.Dev != st.Dev {
			return name
		}
		name = parent
	}
}
