//go:build windows

package backend

import "golang.org/x/sys/windows"

// renameDurable renames tmp over p and has Windows write the rename through
// to the disk before returning (os.Rename does not), so that after a power
// loss the new name is there together with the file's data, which Save has
// synced already.
func renameDurable(tmp, p string) error {
	from, err := windows.UTF16PtrFromString(tmp)
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(from, to, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}
