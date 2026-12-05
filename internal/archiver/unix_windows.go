package archiver

import (
	"io/fs"
	"os"

	"github.com/max-zit/backupzit/internal/repo"
)

func unixMeta(string, fs.FileInfo) *repo.UnixMeta { return nil }

func deviceOf(fs.FileInfo) (uint64, bool) { return 0, false }

// openFile opens a file to back up (a VSS snapshot or the live file).
func openFile(p string) (*os.File, error) { return os.Open(p) } // #nosec G304 -- a file the job backs up

// sameAsWalked: Windows reads from a VSS snapshot nobody can change.
func sameAsWalked(*os.File, fs.FileInfo) error { return nil }
