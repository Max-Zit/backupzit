package tape

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// PruneMirrors removes the mirrors of the sets the storage target of drive
// no longer keeps (review L1): the console lists the sets it still has
// (live); a set this agent wrote through drive that is not among them was
// recycled or expired. Sets of another drive (another target sharing the
// tape folder), sets written before the drive was kept, and sets newer than
// the newest live set this agent has (a console restored from an older
// backup does not know them yet) are left alone. It returns the sets
// removed.
func PruneMirrors(root, drive string, live []string) ([]string, error) {
	if root == "" {
		root = DefaultMirrorDir
	}
	if drive == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var cutoff time.Time
	for _, id := range live {
		if st, err := LoadSetState(root, id); err == nil && st.Drive == drive && st.Created.After(cutoff) {
			cutoff = st.Created
		}
	}
	var removed []string
	for _, e := range entries {
		id := e.Name()
		if !e.IsDir() || !ValidUUID(id) || slices.Contains(live, id) {
			continue
		}
		st, err := LoadSetState(root, id)
		if err != nil || st.Drive != drive || !st.Created.Before(cutoff) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(root, id)); err != nil {
			return removed, err
		}
		removed = append(removed, id)
	}
	return removed, nil
}

// PruneStaging removes the staging folders of restores (<set>/staging-<run>)
// nothing was written to for longer than age: left behind by an agent that
// stopped in the middle of a restore (review L1).
func PruneStaging(root string, age time.Duration, now time.Time) []string {
	if root == "" {
		root = DefaultMirrorDir
	}
	sets, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var removed []string
	for _, s := range sets {
		if !s.IsDir() || !ValidUUID(s.Name()) {
			continue
		}
		dir := filepath.Join(root, s.Name())
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() || !strings.HasPrefix(e.Name(), "staging-") {
				continue
			}
			p := filepath.Join(dir, e.Name())
			if newest(p).Add(age).After(now) {
				continue
			}
			if os.RemoveAll(p) == nil {
				removed = append(removed, p)
			}
		}
	}
	return removed
}

// newest is the latest modification time in the tree at p (links are not
// followed).
func newest(p string) time.Time {
	var t time.Time
	_ = filepath.WalkDir(p, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if fi, err := d.Info(); err == nil && fi.ModTime().After(t) {
			t = fi.ModTime()
		}
		return nil
	})
	return t
}
