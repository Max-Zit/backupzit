package archiver

import (
	"errors"
	"io/fs"
	"os"

	"github.com/max-zit/backupzit/internal/repo"
	"golang.org/x/sys/windows"
)

func unixMeta(string, fs.FileInfo) (*repo.UnixMeta, error) { return nil, nil }

func deviceOf(fs.FileInfo) (uint64, bool) { return 0, false }

// openFile opens a file to back up (a VSS snapshot or the live file).
func openFile(p string) (*os.File, error) { return os.Open(p) } // #nosec G304 -- a file the job backs up

// walkedID is the file the walk saw with its volume serial number and file
// index, taken from a handle when the walk saw it.
type walkedID struct {
	fs.FileInfo
	vol, hi, lo uint32
}

// pinWalked records the identity of a file read live (not from a VSS
// snapshot, which nobody can change): between the walk and the read, a
// user may rename a folder on the path and put a junction to someone
// else's folder in its place (junctions need no privilege), and the agent
// would store that other user's file under this path (0.72 review R1-5;
// on Unix the walk's inode and O_NOFOLLOW do this). The handle does not
// follow a reparse point in the last element. When the file cannot be
// opened now, nothing is recorded: its read fails or reads what is there.
func pinWalked(p string, live bool, fi fs.FileInfo) fs.FileInfo {
	if !live {
		return fi
	}
	name, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return fi
	}
	h, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return fi
	}
	defer windows.CloseHandle(h) //nolint:errcheck // read-only handle
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return fi
	}
	return &walkedID{FileInfo: fi, vol: info.VolumeSerialNumber, hi: info.FileIndexHigh, lo: info.FileIndexLow}
}

// sameAsWalked checks that a file read live is the one the walk saw (same
// volume and file index); a file of a VSS snapshot is not checked.
func sameAsWalked(f *os.File, walked fs.FileInfo) error {
	w, ok := walked.(*walkedID)
	if !ok {
		return nil
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info); err != nil {
		return err
	}
	// Not FILE_ATTRIBUTE_REPARSE_POINT: deduplicated and cloud files carry
	// it and are regular files of the walk.
	if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 ||
		info.VolumeSerialNumber != w.vol || info.FileIndexHigh != w.hi || info.FileIndexLow != w.lo {
		return errChangedWhileRead
	}
	return nil
}

// errChangedWhileRead: the file was replaced (by a junction, a link or
// another file) between the walk and the read; only this file fails.
var errChangedWhileRead = errors.New("the file was replaced between listing and reading it (by a link or another file); not backed up")
