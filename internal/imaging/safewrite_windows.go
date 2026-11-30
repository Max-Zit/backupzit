//go:build windows

package imaging

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// createStream opens the alternate data stream rel ("dir\file:stream")
// below root for writing (emptied); display names it. os.Root does not open
// stream names, so the file is opened (or created) through the root, and
// the stream is opened relative to that handle (NtCreateFile with the file
// as root directory): no path is resolved again, so no link swapped in
// meanwhile can lead elsewhere.
func createStream(root *os.Root, rel, display string) (*os.File, error) {
	base := streamBase(rel)
	bf, err := root.OpenFile(base, os.O_RDONLY, 0)
	if errors.Is(err, fs.ErrNotExist) {
		bf, err = root.OpenFile(base, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	}
	if err != nil {
		return nil, err
	}
	defer bf.Close()                                         //nolint:errcheck // the handle the stream is opened relative to
	name, err := windows.NewNTUnicodeString(rel[len(base):]) // ":stream" or ":stream:$DATA"
	if err != nil {
		return nil, err
	}
	oa := &windows.OBJECT_ATTRIBUTES{
		RootDirectory: windows.Handle(bf.Fd()),
		ObjectName:    name,
		Attributes:    windows.OBJ_CASE_INSENSITIVE,
	}
	oa.Length = uint32(unsafe.Sizeof(*oa)) // #nosec G103 -- size of the structure the API expects
	var h windows.Handle
	var iosb windows.IO_STATUS_BLOCK
	err = windows.NtCreateFile(&h, windows.FILE_GENERIC_WRITE|windows.SYNCHRONIZE, oa, &iosb, nil, windows.FILE_ATTRIBUTE_NORMAL,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, windows.FILE_OVERWRITE_IF,
		windows.FILE_NON_DIRECTORY_FILE|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0)
	if err != nil {
		return nil, fmt.Errorf("open stream %s: %w", display, err)
	}
	return os.NewFile(uintptr(h), display), nil
}

// chmodDir sets the attributes Go maps the permissions to on the folder
// rel in root (on Windows a hard link needs write access to its target).
func chmodDir(root *os.Root, rel string, m fs.FileMode) error { return root.Chmod(rel, m) }

// chtimesDir sets the times of the folder rel in root.
func chtimesDir(root *os.Root, rel string, mtime time.Time) error {
	return root.Chtimes(rel, mtime, mtime)
}

// FileKey identifies a file a restore wrote (KeyOf): its volume serial
// number and file index, which a rename keeps. The zero key (folders, or
// not known) identifies nothing.
type FileKey struct {
	vol uint32
	idx uint64
}

// keyOf returns the volume serial number and file index of f.
func keyOf(f *os.File) FileKey {
	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &fi); err != nil {
		return FileKey{}
	}
	return FileKey{vol: fi.VolumeSerialNumber, idx: uint64(fi.FileIndexHigh)<<32 | uint64(fi.FileIndexLow)}
}

// errReplaced: the entry at a restored file's name is another file now.
var errReplaced = errors.New("another file was put at its name while the restore ran")

// setAttrs adds read-only, hidden and system (attrs) to the entry rel in
// root. The entry is opened relative to its folder and as it is
// (FILE_OPEN_REPARSE_POINT), so a link put at the name is changed itself;
// with a key it must still be that file.
func setAttrs(root *os.Root, rel string, attrs uint32, key FileKey) error {
	dir, name := filepath.Dir(rel), filepath.Base(rel)
	if name == "." || name == string(filepath.Separator) {
		return nil // the restore folder itself keeps its attributes
	}
	df, err := root.Open(dir)
	if err != nil {
		return err
	}
	defer df.Close() //nolint:errcheck // the folder the entry is opened relative to
	n, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return err
	}
	oa := &windows.OBJECT_ATTRIBUTES{RootDirectory: windows.Handle(df.Fd()), ObjectName: n, Attributes: windows.OBJ_CASE_INSENSITIVE}
	oa.Length = uint32(unsafe.Sizeof(*oa)) // #nosec G103 -- size of the structure the API expects
	var h windows.Handle
	var iosb windows.IO_STATUS_BLOCK
	if err := windows.NtCreateFile(&h, windows.FILE_READ_ATTRIBUTES|windows.FILE_WRITE_ATTRIBUTES|windows.SYNCHRONIZE, oa, &iosb, nil, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, windows.FILE_OPEN,
		windows.FILE_OPEN_REPARSE_POINT|windows.FILE_OPEN_FOR_BACKUP_INTENT|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0); err != nil {
		if st, ok := err.(windows.NTStatus); ok {
			return st.Errno()
		}
		return err
	}
	defer windows.CloseHandle(h) //nolint:errcheck // closed after the change
	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &fi); err != nil {
		return err
	}
	if key != (FileKey{}) && key != (FileKey{vol: fi.VolumeSerialNumber, idx: uint64(fi.FileIndexHigh)<<32 | uint64(fi.FileIndexLow)}) {
		return errReplaced
	}
	next := fi.FileAttributes | attrs&DOSAttrs
	if next == fi.FileAttributes {
		return nil
	}
	// FILE_BASIC_INFO: zero times are left as they are.
	var bi struct {
		creation, access, write, change int64
		attrs                           uint32
		_                               uint32
	}
	bi.attrs = next
	return windows.SetFileInformationByHandle(h, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&bi)), uint32(unsafe.Sizeof(bi))) // #nosec G103 -- structure the API expects
}
