//go:build windows

package fsutil

import (
	"strings"

	"golang.org/x/sys/windows"
)

// LongPath returns p with 8.3 short names (C:\PROGRA~3) replaced by the
// long names the folder listing shows (C:\ProgramData), so that checks by
// name, such as leaving the agent's configuration out of a backup (X2),
// see the real names. A path that does not exist, or cannot be resolved,
// is returned as it is.
func LongPath(p string) string {
	if !strings.Contains(p, "~") {
		return p // no short name in it
	}
	in, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return p
	}
	buf := make([]uint16, windows.MAX_PATH)
	for range 3 {
		n, err := windows.GetLongPathName(in, &buf[0], uint32(len(buf))) // #nosec G115 -- buf is at most a few times MAX_PATH long
		if err != nil || n == 0 {
			return p
		}
		if int(n) < len(buf) {
			return windows.UTF16ToString(buf[:n])
		}
		buf = make([]uint16, n) // n counts the closing NUL here
	}
	return p
}
