package sysbackup

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"syscall"
)

// The files of a restored system are those of the backup: a name that is a
// configuration file on a normal system can be a named pipe (opening it
// blocks for ever), a device, or a link to /dev/zero or to a file of the
// machine that restores. So they are opened only through an os.Root on the
// restored system, and only when they are regular files.

// maxConfigFile bounds a configuration file read into memory.
const maxConfigFile = 1 << 20

// openRegular opens the regular file name of the restored system for
// reading. It is looked at before it is opened, because opening alone can
// act on a device.
func openRegular(r *os.Root, name string) (*os.File, fs.FileInfo, error) {
	fi, err := r.Stat(name)
	if err != nil {
		return nil, nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%s is not a regular file", name)
	}
	f, err := r.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	if fi, err = f.Stat(); err == nil && !fi.Mode().IsRegular() {
		err = fmt.Errorf("%s is not a regular file", name)
	}
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, fi, nil
}

// readConfig reads a configuration file of the restored system.
func readConfig(r *os.Root, name string) ([]byte, fs.FileMode, error) {
	f, fi, err := openRegular(r, name)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxConfigFile+1))
	if err != nil {
		return nil, 0, err
	}
	if len(b) > maxConfigFile {
		return nil, 0, fmt.Errorf("%s is larger than %d MiB", name, maxConfigFile>>20)
	}
	return b, fi.Mode().Perm(), nil
}

// createNew creates the file name of the restored system. What is at that
// name is removed, never written through.
func createNew(r *os.Root, name string, perm fs.FileMode) (*os.File, error) {
	if err := r.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return r.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
}

// readDir lists the folder dir of the restored system (nil when it is none).
func readDir(r *os.Root, dir string) []fs.DirEntry {
	if fi, err := r.Stat(dir); err != nil || !fi.IsDir() {
		return nil
	}
	f, err := r.Open(dir)
	if err != nil {
		return nil
	}
	defer f.Close()
	entries, _ := f.ReadDir(-1)
	return entries
}

// findFold returns the path of the folder (or regular file) name in dir,
// whatever its case; "" when there is none.
func findFold(r *os.Root, dir, name string, folder bool) string {
	for _, e := range readDir(r, dir) {
		if strings.EqualFold(e.Name(), name) && (folder && e.IsDir() || !folder && e.Type().IsRegular()) {
			return path.Join(dir, e.Name())
		}
	}
	return ""
}

// copyFile copies a program of the restored system within it.
func copyFile(r *os.Root, src, dst string) error {
	in, _, err := openRegular(r, src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := createNew(r, dst, 0o755)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}
