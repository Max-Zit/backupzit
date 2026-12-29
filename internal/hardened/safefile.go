package hardened

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// The storage folder belongs to the service's account, but the administrator's
// commands ("undelete", "clock --accept") write there as root. So a file is
// never written at a name somebody else could have prepared: it is made new
// under a random name in the opened folder, gets the owner of that folder and
// then takes the place of the old one. A link is replaced, never followed.

// tempName is a new name for an unfinished file; Sweep removes those left
// behind.
func tempName() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return ".tmp-" + hex.EncodeToString(b[:]), nil
}

// openRegular opens a file for reading, but no link and nothing that is not a
// file (a pipe would block).
func openRegular(p string) (*os.File, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|openNoFollow, 0) // #nosec G304 -- the repository's own metadata and key files
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err == nil && !fi.Mode().IsRegular() {
		err = fmt.Errorf("%s is not a regular file", p)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// WriteConfigFile puts a file into the configuration folder dir in place of
// the one there. A link at that name is refused: the administrator decides
// what becomes of it.
func WriteConfigFile(dir, name string, data []byte, mode os.FileMode) error {
	if err := checkNotLinked(filepath.Join(dir, name)); err != nil {
		return err
	}
	return writeFileIn(dir, true, name, data, mode)
}

func checkNotLinked(p string) error {
	fi, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is a link or not a regular file; nothing was changed", p)
	}
	return nil
}
