package repo

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
)

// A reader that holds no lock for as long as it reads (the disk servers of
// instant recovery run for days, the console's file browser keeps
// repositories open) can meet a prune, also one of another computer: it
// keeps every blob the backups use, but may store it again in another pack
// and delete the one the reader's index names. So a blob whose pack is gone
// is looked up again in the index as it is on the storage now. The fresh
// index is loaded apart from the one in use, which serves the other readers
// meanwhile (for that time both are in memory), and then takes its place.
//
// With a lock held no prune can run: then a missing pack is lost data and
// nothing is loaded again.

// maxMoves bounds how often one read follows a blob to another pack.
const maxMoves = 3

// Variables for tests.
var (
	// packMissRecheck is how long a pack found missing, with the index
	// naming nothing else for the blob, counts as lost: until then its
	// other blobs fail at once, without a look at the storage each.
	packMissRecheck = time.Minute
	// blobMissRecheck is the same for blobs the index does not know at all.
	blobMissRecheck = 10 * time.Second
	// reloadPause is the wait before the index is looked at again when it
	// changed but still names the missing pack (a storage whose listing
	// lags, a prune that is just running) or could not be loaded.
	reloadPause = 2 * time.Second
)

// maxMissed bounds the packs remembered as missing.
const maxMissed = 10000

// moves is what a Repository knows about packs that went missing.
type moves struct {
	missed     map[ID]time.Time // when the pack was found lost
	missedBlob time.Time        // when a blob in no index file was last looked for
}

// followMoved runs read, which reads the blob h at the place the index
// names, again when that place is gone and the index on the storage names
// another one.
func (r *Repository) followMoved(ctx context.Context, h BlobHandle, read func() ([]byte, error)) ([]byte, error) {
	for range maxMoves {
		loc, known := r.idx.Lookup(h)
		b, err := read()
		if err == nil || ctx.Err() != nil || !r.moved(ctx, h, loc, known, err) {
			return b, err
		}
	}
	return read()
}

// moved tells whether the blob h, which could not be read at loc (known:
// the index had it) because of err, is somewhere else now, after loading
// the index again if it changed on the storage.
func (r *Repository) moved(ctx context.Context, h BlobHandle, loc Location, known bool, err error) bool {
	if known {
		var se blobStorageError
		if !errors.As(err, &se) {
			return false // it was read, and is damaged
		}
		if errors.Is(err, backend.ErrConnectionLost) {
			return false // nothing can be asked now
		}
		if !errors.Is(err, backend.ErrNotFound) {
			// A file kept open here and deleted by another computer fails
			// with an error of its own (a stale handle).
			if _, serr := r.be.Size(ctx, packName(loc.Pack)); !errors.Is(serr, backend.ErrNotFound) {
				return false
			}
		}
	}
	if !r.mayMeetPrune() {
		return false
	}
	// One reader looks, the others wait for what it finds.
	r.movesMu.Lock()
	defer r.movesMu.Unlock()
	elsewhere := func() bool {
		l, ok := r.idx.Lookup(h)
		return ok && (!known || l != loc)
	}
	if elsewhere() {
		return true
	}
	if known {
		if at, ok := r.moves.missed[loc.Pack]; ok && time.Since(at) < packMissRecheck {
			return false
		}
	} else if time.Since(r.moves.missedBlob) < blobMissRecheck {
		return false
	}
	for i := range 3 {
		if i > 0 {
			select {
			case <-ctx.Done():
				return false
			case <-time.After(reloadPause << (i - 1)):
			}
		}
		changed, err := r.reloadChangedIndex(ctx)
		if err != nil {
			continue
		}
		if elsewhere() {
			return true
		}
		if !changed {
			break
		}
	}
	if ctx.Err() != nil {
		return false // not looked at to the end
	}
	if !known {
		r.moves.missedBlob = time.Now()
		return false
	}
	if r.moves.missed == nil || len(r.moves.missed) >= maxMissed {
		r.moves.missed = map[ID]time.Time{}
	}
	r.moves.missed[loc.Pack] = time.Now()
	return false
}

// mayMeetPrune tells whether a prune can run while this value reads: it
// holds no lock, or lost it. A value that has written keeps its index: that
// also names packs no index file lists yet.
func (r *Repository) mayMeetPrune() bool {
	r.locksMu.Lock()
	held := len(r.locks) > 0
	r.locksMu.Unlock()
	if held && r.lockErr() == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stats.NewBlobs == 0 && len(r.pending) == 0 && r.inflight == 0
}

// reloadChangedIndex loads the index again when the storage lists other
// index files than the ones loaded, and reports whether it did.
func (r *Repository) reloadChangedIndex(ctx context.Context) (bool, error) {
	names, err := r.be.List(ctx, "index")
	if err != nil {
		return false, fmt.Errorf("list index: %w", err)
	}
	r.indexMu.Lock()
	known := map[string]bool{}
	for n := range r.indexFiles {
		known[n] = true
	}
	for _, n := range r.damagedIndex {
		known[n] = true
	}
	r.indexMu.Unlock()
	same := len(names) == len(known)
	for _, n := range names {
		same = same && known[n]
	}
	if same {
		return false, nil
	}
	if len(names) == 0 {
		return false, errors.New("the storage lists no index files at all: a folder may be missing or not mounted")
	}
	// A repository value of its own loads it, as Open does: also from
	// damaged index files.
	n := &Repository{be: r.be, cfg: r.cfg, aead: r.aead, dec: r.dec, idx: newIndex(), maxUploads: r.maxUploads}
	if err := n.loadIndex(ctx, nil); err != nil {
		return false, err
	}
	r.idx.replaceWith(n.idx)
	r.indexMu.Lock()
	r.indexFiles, r.damagedIndex, r.unreadablePacks = n.indexFiles, n.damagedIndex, n.unreadablePacks
	r.indexMu.Unlock()
	return true, nil
}
