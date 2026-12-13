package restorer

import (
	"strings"

	"golang.org/x/sys/windows"
)

// volumeName is the root of the volume that holds p ("D:\", a mounted
// folder or \\server\share\).
func volumeName(p string) string {
	if v, err := volumePath(p); err == nil {
		return v
	}
	return p
}

// volumeKey identifies the volume of the existing path p.
func volumeKey(p string) (string, error) {
	v, err := volumePath(p)
	return strings.ToUpper(v), err
}

func volumePath(p string) (string, error) {
	u, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return "", err
	}
	buf := make([]uint16, windows.MAX_LONG_PATH)
	if err := windows.GetVolumePathName(u, &buf[0], uint32(len(buf))); err != nil { // #nosec G115 -- length of a small buffer for a Windows API call
		return "", err
	}
	return windows.UTF16ToString(buf), nil
}

// compressingFS: NTFS compression is not looked at (rare on restore targets).
func compressingFS(string) bool { return false }
