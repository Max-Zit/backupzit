package repo

import (
	"context"
	"errors"
	"fmt"

	"github.com/max-zit/backupzit/internal/backend"
)

// Prune deletes the data no snapshot needs, so a snapshot missing from the
// listing loses its data. SFTP, SMB and local storage list a folder that is
// not there at this moment (a share being connected again, a volume that is
// not mounted yet) as an empty one, without an error, and object storage may
// answer with a part of the list. The listing prune relies on is therefore
// compared with the snapshots this repository value has seen before and with
// a second listing (0.82).

// noteSnapshots remembers snapshot files seen on the storage or written.
func (r *Repository) noteSnapshots(names ...string) {
	r.snapMu.Lock()
	defer r.snapMu.Unlock()
	if r.snapSeen == nil {
		r.snapSeen = map[string]bool{}
	}
	for _, n := range names {
		r.snapSeen[n] = true
	}
}

// snapshotGone forgets a snapshot this value removed.
func (r *Repository) snapshotGone(name string) {
	r.snapMu.Lock()
	defer r.snapMu.Unlock()
	delete(r.snapSeen, name)
	r.snapRemoved = true
}

func (r *Repository) seenSnapshots() (names []string, removed bool) {
	r.snapMu.Lock()
	defer r.snapMu.Unlock()
	for n := range r.snapSeen {
		names = append(names, n)
	}
	return names, r.snapRemoved
}

// listAllSnapshots is ListSnapshots for a prune: it fails when a snapshot
// that is on the storage is missing from the listing.
func (r *Repository) listAllSnapshots(ctx context.Context) ([]*Snapshot, error) {
	before, removed := r.seenSnapshots()
	sns, err := r.ListSnapshots(ctx)
	if err != nil {
		return nil, err
	}
	if len(sns) == 0 && !removed {
		// No backup at all, and not because this program just removed the
		// last one: give a storage that is coming back a moment.
		if err := sleep(ctx, DefaultRetryPause); err != nil {
			return nil, err
		}
	}
	again, err := r.be.List(ctx, "snapshots")
	if err != nil {
		return nil, err
	}
	listed := make(map[string]bool, len(sns))
	for _, sn := range sns {
		listed["snapshots/"+sn.ID.String()] = true
	}
	for _, n := range append(before, again...) {
		if listed[n] {
			continue
		}
		listed[n] = true // looked up once
		var there bool
		err := Tries(ctx, 0, func() error {
			_, err := r.be.Size(ctx, n)
			if errors.Is(err, backend.ErrNotFound) {
				return nil
			}
			there = err == nil
			return err
		})
		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case err != nil:
			return nil, fmt.Errorf("backup %s is missing from the storage's listing and could not be looked up: %w; nothing was pruned", shortName(n), err)
		case there:
			return nil, fmt.Errorf("backup %s is on the storage but was missing from its listing: the storage listed the backups incompletely; nothing was pruned (check the storage and try again)", shortName(n))
		}
	}
	if len(sns) == 0 && len(before) > 0 {
		// Backups that were there are gone, all of them, and this program did
		// not remove the last ones: more likely the folder is not there at
		// this moment (a share that dropped), and then every pack would look
		// unused.
		return nil, fmt.Errorf("the storage lists no backup any more, although it had %d a moment ago; nothing was pruned (check that the storage is connected and try again)", len(before))
	}
	return sns, nil
}

// shortName is the short ID in a snapshot file's name.
func shortName(name string) string {
	if n := len("snapshots/"); len(name) > n+8 {
		return name[n : n+8]
	}
	return name
}

// oldIndexFiles are the index files a new index replaces: those listed now
// and those this value has loaded. One missing from an incomplete listing
// would stay and name packs that are deleted next, and readers could look
// for the data there.
func (r *Repository) oldIndexFiles(ctx context.Context) ([]string, error) {
	names, err := r.be.List(ctx, "index")
	if err != nil {
		return nil, err
	}
	listed := make(map[string]bool, len(names))
	for _, n := range names {
		listed[n] = true
	}
	r.indexMu.Lock()
	defer r.indexMu.Unlock()
	for n := range r.indexFiles {
		if !listed[n] {
			names = append(names, n)
		}
	}
	return names, nil
}
