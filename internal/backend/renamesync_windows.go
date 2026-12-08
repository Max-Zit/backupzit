//go:build windows

package backend

import (
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// renameDurable renames tmp over p and has Windows write the rename through
// to the disk before returning (os.Rename does not), so that after a power
// loss the new name is there together with the file's data, which Save has
// synced already.
func renameDurable(tmp, p string) error {
	from, err := windows.UTF16PtrFromString(longPath(tmp))
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(longPath(p))
	if err != nil {
		return err
	}
	return windows.MoveFileEx(from, to, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}

// longPath gives a path of MAX_PATH or more the \\?\ form MoveFileEx needs
// for it (os.Rename does the same inside the os package): a repository deep
// in a share or folder otherwise fails on every save. The form takes the
// path as it is, so it is made absolute and clean first.
func longPath(p string) string {
	if len(p) < 248 || strings.HasPrefix(p, `\\?\`) {
		return p
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	if strings.HasPrefix(abs, `\\`) {
		return `\\?\UNC\` + abs[2:] // \\server\share\... → \\?\UNC\server\share\...
	}
	return `\\?\` + abs
}
