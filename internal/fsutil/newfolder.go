package fsutil

import (
	"errors"
	"fmt"
	"io"
	"os"
)

// NewSub creates the folder name in d and opens it. It must not exist: a name
// that a user of the computer could guess may hold a folder or link they put
// there. The folder is 0700 until it gets other permissions.
func (d *Dir) NewSub(name string) (*Dir, error) {
	if err := d.root.Mkdir(name, 0o700); err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("%s exists already", d.Join(name))
		}
		return nil, err
	}
	// Opened with a look at what is there now; a link put in its place since
	// is not followed.
	changed := fmt.Errorf("%s was changed while it was created", d.Join(name))
	e, err := d.lstat(name)
	if err != nil {
		return nil, err
	}
	if e.kind != entryDir {
		return nil, changed
	}
	n, err := d.sub(name, false, 0, false, 0o700)
	if err != nil {
		return nil, err
	}
	// Somebody who may write in d can have moved another folder to the name.
	if ok, err := n.justMade(); err != nil || !ok {
		_ = n.Close()
		_ = d.root.Remove(name) // only an empty one goes
		return nil, errors.Join(changed, err)
	}
	return n, nil
}

// empty tells whether the folder holds nothing.
func (d *Dir) empty() (bool, error) {
	f, err := d.root.Open(".")
	if err != nil {
		return false, err
	}
	defer f.Close() //nolint:errcheck // read-only handle
	_, err = f.ReadDir(1)
	if errors.Is(err, io.EOF) {
		return true, nil
	}
	return false, err
}

// Again opens the same folder once more, for a caller that closes it.
func (d *Dir) Again() (*Dir, error) {
	r, err := d.root.OpenRoot(".")
	if err != nil {
		return nil, err
	}
	return &Dir{root: r, path: d.path}, nil
}

// OpenExisting opens the folder p at its place, following only links of the
// system or an administrator, and creates nothing.
func OpenExisting(p string) (*Dir, error) { return openOriginal(p, 0, false) }
