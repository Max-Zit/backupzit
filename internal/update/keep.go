package update

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
)

// The package of the last successful update (idea from gtawelt, #133): a
// failed installation of a newer deb or rpm can leave the package manager
// naming the new version, half configured, with some of its files on disk.
// Restoring the previous program is not enough, so the package that was
// installed last is kept, with the signed release list it came from, and
// installed again on a rollback. Only one is kept, in a folder only root
// can use, and it is checked again (signature, version, kind, SHA-256)
// before it is installed.

// keptInfo names the kept package and holds its signed release list.
const keptInfo = "kept.json"

type keptPackage struct {
	Manifest  []byte `json:"manifest"`
	Signature string `json:"signature"`
	File      string `json:"file"`
}

// KeepPackage keeps pkg, the verified file f of the signed release list
// (manifest, sig), in dir as the package of the last successful update;
// the one kept before is removed. pkg is moved there.
func KeepPackage(dir string, manifest []byte, sig string, f File, pkg string) error {
	if f.Name == "" || f.Name != filepath.Base(f.Name) || f.Name == keptInfo {
		return fmt.Errorf("invalid package name %q", f.Name)
	}
	if err := ownFolder(dir); err != nil {
		return err
	}
	// The old list first: a half-replaced folder never verifies.
	if err := os.Remove(filepath.Join(dir, keptInfo)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Name() != f.Name {
			_ = os.RemoveAll(filepath.Join(dir, e.Name()))
		}
	}
	dst := filepath.Join(dir, f.Name)
	if err := os.Rename(pkg, dst); err != nil {
		// Another file system: copy it.
		if err := copyRegular(pkg, dst); err != nil {
			return err
		}
		_ = os.Remove(pkg)
	}
	if err := os.Chmod(dst, 0o600); err != nil {
		return err
	}
	return WriteJSON(filepath.Join(dir, keptInfo), keptPackage{Manifest: manifest, Signature: sig, File: f.Name}, 0o600)
}

// KeptPackage returns the path and release entry of the package kept in
// dir if it verifies: the release list is signed with keys (TrustedKeys
// when nil), is of version, names the file as one of kinds in format, and
// the file is a regular file with the listed size and SHA-256.
func KeptPackage(dir string, keys []string, version string, kinds []string, format string) (string, File, error) {
	var k keptPackage
	if err := ReadJSON(filepath.Join(dir, keptInfo), &k); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", File{}, errors.New("no package of an earlier update is kept")
		}
		return "", File{}, err
	}
	m, err := Verify(k.Manifest, k.Signature, keys)
	if err != nil {
		return "", File{}, fmt.Errorf("the kept package: %w", err)
	}
	if m.Version != version {
		return "", File{}, fmt.Errorf("the kept package is of version %s, not %s", m.Version, version)
	}
	var f *File
	for i := range m.Files {
		if m.Files[i].Name == k.File {
			f = &m.Files[i]
		}
	}
	if f == nil || !slices.Contains(kinds, f.Kind) || f.Format != format {
		return "", File{}, fmt.Errorf("the kept package %s is not a %s package of this program", k.File, format)
	}
	p := filepath.Join(dir, f.Name)
	fi, err := os.Lstat(p)
	if err != nil {
		return "", File{}, err
	}
	if !fi.Mode().IsRegular() {
		return "", File{}, fmt.Errorf("%s is not a regular file", p)
	}
	if err := CheckFile(p, *f); err != nil {
		return "", File{}, err
	}
	return p, *f, nil
}

// ReinstallCommand installs a kept package again over a newer or broken
// installation of the same package.
func ReinstallCommand(format, path string) []string {
	if format == "rpm" {
		return []string{"rpm", "-U", "--oldpackage", "--replacepkgs", path}
	}
	return []string{"dpkg", "-i", path}
}

// ownFolder makes dir a real folder (not a link) of this process's user
// that only it may use.
func ownFolder(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a folder", dir)
	}
	if err := checkOwnUser(dir, fi); err != nil {
		return err
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return os.Chmod(dir, 0o700) // #nosec G302 -- a folder: 0700 is its owner only
	}
	return nil
}
