//go:build !linux

package hardened

import (
	"os"
	"path/filepath"
)

const openNoFollow = 0

// writeFileIn: the hardened repository runs on Linux; elsewhere (tests,
// development) nobody else writes to its folders.
func writeFileIn(dir string, _ bool, name string, data []byte, mode os.FileMode) error {
	tmp, err := tempName()
	if err != nil {
		return err
	}
	tmp = filepath.Join(dir, tmp)
	defer os.Remove(tmp)                                                // no-op after the rename
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode) // #nosec G304 -- the repository's own folders
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil {
		return err
	}
	return syncDir(dir)
}

func makeMetaDir(root, name string) error { return os.MkdirAll(filepath.Join(root, name), 0o700) }
