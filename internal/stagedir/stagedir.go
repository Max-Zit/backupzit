// Package stagedir cleans up after database backups and restores that were
// cut off (a killed agent, power loss): their working folders hold dumps of
// whole databases that are not encrypted. A run holds a lock on a file in
// its folder; a later run removes old folders whose lock is free.
package stagedir

import (
	"bufio"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// LockName is the lock file in a working folder (left out of the backup).
const LockName = ".backupzit-lock"

const (
	// lockedAge is when a folder whose lock is free counts as left behind.
	lockedAge = 48 * time.Hour
	// plainAge is the same for one without a lock file, of a version before
	// 0.81: nothing but its age and the open files tell.
	plainAge = 7 * 24 * time.Hour
)

// errBusy: another process holds the lock.
var errBusy = errors.New("the lock is held")

// Hold locks the new working folder dir. done releases the lock and removes
// the folder.
func Hold(dir string) (done func(), err error) {
	r, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	f, err := r.OpenFile(LockName, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := tryLock(f); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() {
		_ = f.Close() // releases the lock; the folder is too new for a clean-up
		_ = os.RemoveAll(dir)
	}, nil
}

// Name returns the pattern of the folders named by one of prefixes and the
// time they were made in nanoseconds.
func Name(prefixes ...string) *regexp.Regexp {
	for i, p := range prefixes {
		prefixes[i] = regexp.QuoteMeta(p)
	}
	return regexp.MustCompile(`^(?:` + strings.Join(prefixes, "|") + `)([0-9]{19})$`)
}

// Clean removes the folders in parent that match name (see Name) and that
// interrupted runs left, and returns them. When in doubt a folder stays.
func Clean(parent string, name *regexp.Regexp) []string { return clean(parent, name, time.Now()) }

func clean(parent string, name *regexp.Regexp, now time.Time) []string {
	r, err := os.OpenRoot(parent)
	if err != nil {
		return nil
	}
	defer r.Close()
	d, err := r.Open(".")
	if err != nil {
		return nil
	}
	entries, _ := d.ReadDir(-1)
	_ = d.Close()
	var removed []string
	for _, e := range entries {
		m := name.FindStringSubmatch(e.Name())
		if m == nil || e.Type() != fs.ModeDir { // never through a link
			continue
		}
		ns, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil {
			continue
		}
		if removeLeft(r, parent, e.Name(), now.Sub(time.Unix(0, ns)), now) {
			removed = append(removed, filepath.Join(parent, e.Name()))
		}
	}
	return removed
}

// removeLeft removes the folder name of r (parent), made age ago, if an
// interrupted run left it.
func removeLeft(r *os.Root, parent, name string, age time.Duration, now time.Time) bool {
	if age < lockedAge {
		return false
	}
	lock := filepath.Join(name, LockName)
	fi, err := r.Lstat(lock)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if age < plainAge || !unchanged(r, name, now.Add(-plainAge)) || inUse(filepath.Join(parent, name)) {
			return false
		}
	case err != nil || !fi.Mode().IsRegular():
		return false
	default:
		f, err := r.OpenFile(lock, os.O_RDWR, 0)
		if err != nil {
			return false
		}
		defer f.Close()
		if tryLock(f) != nil {
			return false // a run still works in it
		}
		if !lockedWhileRemoving {
			_ = f.Close()
		}
	}
	if clusterRuns(r, name) {
		return false
	}
	return r.RemoveAll(name) == nil // links in it are removed, not followed
}

// walk calls f for everything below the folder name of r.
func walk(r *os.Root, name string, f func(p string, d fs.DirEntry) error) error {
	sub, err := r.OpenRoot(name)
	if err != nil {
		return err
	}
	defer sub.Close()
	return fs.WalkDir(sub.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return f(filepath.Join(name, filepath.FromSlash(p)), d)
	})
}

// unchanged tells whether nothing in the folder changed after t.
func unchanged(r *os.Root, name string, t time.Time) bool {
	return walk(r, name, func(_ string, d fs.DirEntry) error {
		fi, err := d.Info()
		if err == nil && fi.ModTime().After(t) {
			err = errBusy
		}
		return err
	}) == nil
}

// clusterRuns tells whether a PostgreSQL server may run from a data folder
// below name: it has a postmaster.pid of a living process, or one that
// cannot be read.
func clusterRuns(r *os.Root, name string) bool {
	return walk(r, name, func(p string, d fs.DirEntry) error {
		if d.Name() != "postmaster.pid" {
			return nil
		}
		fi, err := r.Lstat(p)
		if err != nil || !fi.Mode().IsRegular() {
			return errBusy
		}
		f, err := r.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		line, err := bufio.NewReader(io.LimitReader(f, 64)).ReadString('\n')
		if err != nil && err != io.EOF {
			return err
		}
		pid, err := strconv.Atoi(strings.TrimSpace(line))
		if err != nil {
			return err
		}
		if pid < 0 {
			pid = -pid // a single-user server
		}
		if pid == 0 || alive(pid) {
			return errBusy
		}
		return nil
	}) != nil
}
