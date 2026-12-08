//go:build !windows

package backend

import (
	"os"
	"path/filepath"
)

// renameDurable renames tmp over p and flushes the folder, so that after a
// power loss the new name is there together with the file's data (which Save
// has synced already): without it a snapshot rename could survive while the
// pack or index rename before it did not. The folder flush is best effort:
// some file systems (network mounts, FUSE) refuse it, and the data is in
// place either way.
func renameDurable(tmp, p string) error {
	if err := os.Rename(tmp, p); err != nil {
		return err
	}
	if d, err := os.Open(filepath.Dir(p)); err == nil { // #nosec G304 -- the folder of an object in the local repository
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}
