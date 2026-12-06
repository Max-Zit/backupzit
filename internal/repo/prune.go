package repo

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
)

// PruneOptions control how aggressively space is reclaimed.
type PruneOptions struct {
	// RepackUnusedRatio: packs whose unused share (by stored bytes) is at
	// least this are rewritten with only their used blobs. Packs that are
	// entirely unused are always deleted. Default 0.3.
	RepackUnusedRatio float64
	// Progress reports phases for logging.
	Progress func(msg string)
	// DryRun only plans: nothing is written or deleted, and the stats tell
	// what a prune would do now (BytesFreed counts the repacked packs'
	// unused data as if every repack worked). A shared lock is enough.
	DryRun bool
	// Without are snapshots a DryRun counts as removed: what removing them
	// and pruning would free (the command line's snapshot remove, #98).
	Without []ID
	// NoRepack keeps packs that are only partly used as they are: only packs
	// no backup uses are deleted. Quicker and nothing is rewritten, but the
	// unused space inside those packs stays.
	NoRepack bool
}

// PruneStats summarises a prune run.
type PruneStats struct {
	Snapshots      int    `json:"snapshots"`
	PacksTotal     int    `json:"packs_total"`
	PacksDeleted   int    `json:"packs_deleted"`
	PacksRepacked  int    `json:"packs_repacked"`
	BlobsRepacked  int    `json:"blobs_repacked"`
	BytesFreed     uint64 `json:"bytes_freed"`
	BytesRemaining uint64 `json:"bytes_remaining"`
	// TempRemoved leftover temporary files of cut-off uploads were removed.
	TempRemoved int `json:"temp_removed,omitempty"`
	// PacksUnindexed were in no index (a backup that stopped before writing
	// one); their size is in BytesUnindexed and in BytesFreed.
	PacksUnindexed int    `json:"packs_unindexed,omitempty"`
	BytesUnindexed uint64 `json:"bytes_unindexed,omitempty"`
	// With NoRepack: the partly used packs kept and the unused bytes in them.
	PacksPartlyUsed int    `json:"packs_partly_used,omitempty"`
	BytesUnusedKept uint64 `json:"bytes_unused_kept,omitempty"`
	// PacksSkipped packs could not be read for repacking (after the
	// backend's retries); they stay as they are, the next prune tries
	// again. SkipReason is the first error.
	PacksSkipped int    `json:"packs_skipped,omitempty"`
	SkipReason   string `json:"skip_reason,omitempty"`
	// PacksRestored were on the storage but not in the index although they
	// hold data backups use and nothing else holds (an index file lost or
	// deleted by hand): verified and put back into the index instead of
	// deleted. PacksUnchecked are such packs that could not be verified now:
	// they stay, neither deleted nor indexed.
	PacksRestored  int `json:"packs_restored,omitempty"`
	PacksUnchecked int `json:"packs_unchecked,omitempty"`
	// PacksGone were in the index but are no longer on the storage (asked
	// for one by one, not only missing from the listing) and held no data
	// backups use: they left the index (MED 4, 0.63).
	PacksGone int `json:"packs_gone,omitempty"`
}

type unindexedVerdict int

const (
	unindexedDelete    unindexedVerdict = iota // garbage: delete it
	unindexedRestore                           // needed and verified: index it
	unindexedUnchecked                         // maybe needed, unverified: leave it
)

// neededUnindexed decides about a pack on the storage that the index does
// not list. It is deleted unless its header lists a blob that a backup uses
// and the index has nowhere else; then it is verified (three tries, as the
// data check does): indexed again when intact, deleted only when every try
// proves it damaged. A header that cannot be read for a storage problem
// leaves the pack alone; a damaged header makes it garbage. A blob the
// index places in a pack the storage no longer has (gone) counts as not
// indexed: this pack may hold its last copy (MED 4, 0.63).
func (r *Repository) neededUnindexed(ctx context.Context, p ID, used map[BlobHandle]bool, gone map[ID]bool) ([]PackedBlob, unindexedVerdict) {
	header, err := r.ReadPackHeader(ctx, p)
	switch {
	case errors.Is(err, errPackHeader), errors.Is(err, backend.ErrNotFound):
		return nil, unindexedDelete
	case err != nil:
		return nil, unindexedUnchecked
	}
	needed := false
	for _, b := range header {
		h := BlobHandle{Type: b.Type, ID: b.ID}
		if !used[h] {
			continue
		}
		if l, ok := r.idx.Lookup(h); !ok || gone[l.Pack] {
			needed = true
			break
		}
	}
	if !needed {
		return nil, unindexedDelete
	}
	var blobs []PackedBlob
	everyTryDamaged := true
	err = Tries(ctx, 0, func() (err error) {
		blobs, err = r.verifyPack(ctx, p)
		if !errors.Is(err, ErrPackDamaged) {
			everyTryDamaged = false
		}
		return err
	})
	switch {
	case err == nil:
		return blobs, unindexedRestore
	case errors.Is(err, ErrPackDamaged) && everyTryDamaged && !errors.Is(err, ErrPackGone):
		return nil, unindexedDelete
	}
	return nil, unindexedUnchecked
}

// gonePacks returns the indexed packs that the listing (onDisk) lacks and
// that the storage, asked for each of them, says are not there (MED 4,
// 0.63). Prune builds the new index from the listing, and SFTP and SMB
// listings skip folders they cannot read without an error (H-N6): a pack
// that is there after all, or that cannot be looked up, stops the prune,
// and so do an empty listing and most packs gone at once (a folder that is
// not mounted rather than lost data, the data check's rule).
func (r *Repository) gonePacks(ctx context.Context, onDisk []ID, indexed []ID) (map[ID]bool, error) {
	gone := map[ID]bool{}
	if len(indexed) == 0 {
		return gone, nil
	}
	if len(onDisk) == 0 {
		return nil, fmt.Errorf("the storage lists no data packs at all although the index names %d: a folder may be missing or not mounted; nothing was pruned", len(indexed))
	}
	listed := make(map[ID]bool, len(onDisk))
	for _, p := range onDisk {
		listed[p] = true
	}
	for _, p := range indexed {
		if listed[p] {
			continue
		}
		var stored bool
		err := Tries(ctx, 0, func() (err error) {
			stored, err = r.PackStored(ctx, p)
			return err
		})
		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case err != nil:
			return nil, fmt.Errorf("pack %s is in the index but not in the storage listing, and it could not be looked up: %w; nothing was pruned", p.Short(), err)
		case stored:
			return nil, fmt.Errorf("pack %s is on the storage but missing from its listing: the storage listed its folders incompletely; nothing was pruned (check the storage and try again)", p.Short())
		}
		gone[p] = true
	}
	if len(gone) > 10 && len(gone)*2 > len(indexed) {
		return nil, fmt.Errorf("%d of %d data packs the index names are missing on the storage: more likely a folder that is not mounted or a wrong location than lost data; nothing was pruned", len(gone), len(indexed))
	}
	return gone, nil
}

// repackGiveUp is how many packs in a row may fail to be read before prune
// stops repacking (the storage is then down, not slow); the packs left
// stay as they are.
const repackGiveUp = 3

// repackGap is how much unused data between two used blobs of a pack is
// read along instead of a second request; repackMaxRead caps one read.
const (
	repackGap     = 1 << 20
	repackMaxRead = 64 << 20
	repackMemory  = 128 << 20
)

// fetchUsed reads the used blobs of pack p in as few ranged reads as
// possible and verifies each of them.
func (r *Repository) fetchUsed(ctx context.Context, p ID, blobs []PackedBlob, used map[BlobHandle]bool) ([]PackedBlob, [][]byte, error) {
	var want []PackedBlob
	for _, b := range blobs {
		if used[BlobHandle{Type: b.Type, ID: b.ID}] {
			want = append(want, b)
		}
	}
	sort.Slice(want, func(i, j int) bool { return want[i].Offset < want[j].Offset })
	data := make([][]byte, len(want))
	for i := 0; i < len(want); {
		start := uint64(want[i].Offset)
		end := start + uint64(want[i].Length)
		j := i + 1
		for j < len(want) {
			o, e := uint64(want[j].Offset), uint64(want[j].Offset)+uint64(want[j].Length)
			if o > end+repackGap || e-start > repackMaxRead {
				break
			}
			end = max(end, e)
			j++
		}
		buf, err := r.be.LoadRange(ctx, packName(p), int64(start), int(end-start)) // #nosec G115 -- pack offsets, below repackMaxRead apart
		if err != nil {
			return nil, nil, err
		}
		if uint64(len(buf)) != end-start {
			return nil, nil, fmt.Errorf("short read: %d of %d bytes", len(buf), end-start)
		}
		for k := i; k < j; k++ {
			off := uint64(want[k].Offset) - start
			stored := buf[off : off+uint64(want[k].Length)]
			if _, err := r.decodeBlob(want[k].ID, want[k].Type, stored, want[k].Raw); err != nil {
				return nil, nil, err
			}
			data[k] = stored
		}
		i = j
	}
	return want, data, nil
}

// Each calls fn for every indexed blob.
func (x *Index) Each(fn func(h BlobHandle, l Location)) {
	x.mu.RLock()
	defer x.mu.RUnlock()
	for h, l := range x.blobs {
		fn(h, x.location(l))
	}
}

// UsedBlobs returns every blob referenced by the repository's snapshots.
func (r *Repository) UsedBlobs(ctx context.Context) (map[BlobHandle]bool, int, error) {
	sns, err := r.ListSnapshots(ctx)
	if err != nil {
		return nil, 0, err
	}
	used, err := r.BlobsOf(ctx, sns)
	return used, len(sns), err
}

// Prune deletes data no longer referenced by any snapshot. The caller must
// hold an exclusive lock. The order of operations keeps the repository
// consistent if prune is interrupted: new packs and the new index are
// written before old index files and packs are deleted.
func (r *Repository) Prune(ctx context.Context, opts PruneOptions) (*PruneStats, error) {
	st, err := r.prune(ctx, opts)
	if err != nil || opts.DryRun || st == nil {
		return st, err
	}
	// Under the exclusive lock no upload of a client that holds a lock is
	// running; a temporary file older than a day is what a cut-off upload
	// left behind. Best effort: a failure here does not fail the prune.
	if n, err := backend.SweepTemp(ctx, r.be, tempFileAge); err != nil {
		logLock("could not remove leftover temporary files", "location", r.be.Location(), "err", err)
	} else {
		st.TempRemoved = n
	}
	return st, nil
}

// tempFileAge is how old a temporary file of a cut-off upload must be before
// prune removes it.
const tempFileAge = 24 * time.Hour

func (r *Repository) prune(ctx context.Context, opts PruneOptions) (*PruneStats, error) {
	if opts.RepackUnusedRatio <= 0 {
		opts.RepackUnusedRatio = 0.3
	}
	say := func(f string, a ...any) {
		if opts.Progress != nil {
			opts.Progress(fmt.Sprintf(f, a...))
		}
	}
	// Prune deletes every pack the index lacks and then all old index files:
	// with a damaged index file the index is built from pack headers, and a
	// pack missing from it may still be needed (B11 review).
	if err := r.errDamagedIndexFiles(); err != nil {
		return nil, err
	}
	if len(opts.Without) > 0 && !opts.DryRun {
		return nil, errors.New("prune: snapshots to leave out are for a dry run only; remove them first")
	}
	st := &PruneStats{}
	// Only what this prune writes is protected from its own deletions below;
	// packs this value stored for earlier backups may be garbage by now.
	r.indexMu.Lock()
	r.wrote = nil
	r.indexMu.Unlock()

	say("reading the backups")
	start := time.Now()
	sns, err := r.ListSnapshots(ctx)
	if err != nil {
		return nil, err
	}
	sns = slices.DeleteFunc(sns, func(sn *Snapshot) bool { return slices.Contains(opts.Without, sn.ID) })
	nsn := len(sns)
	used, err := r.BlobsOf(ctx, sns)
	if err != nil {
		return nil, err
	}
	st.Snapshots = nsn
	say("read %d backups in %s", nsn, time.Since(start).Round(time.Second))
	oldIndexes, err := r.be.List(ctx, "index")
	if err != nil {
		return nil, err
	}
	onDisk, err := r.ListPacks(ctx)
	if err != nil {
		return nil, err
	}
	st.PacksTotal = len(onDisk)

	// Group indexed blobs by pack.
	type packInfo struct {
		blobs                 []PackedBlob
		usedBytes, totalBytes uint64
	}
	packs := map[ID]*packInfo{}
	r.idx.Each(func(h BlobHandle, l Location) {
		pi := packs[l.Pack]
		if pi == nil {
			pi = &packInfo{}
			packs[l.Pack] = pi
		}
		pb := PackedBlob{Type: h.Type, ID: h.ID, Offset: l.Offset, Length: l.Length, Raw: l.Raw}
		pi.blobs = append(pi.blobs, pb)
		pi.totalBytes += uint64(l.Length)
		if used[h] {
			pi.usedBytes += uint64(l.Length)
		}
	})

	// Indexed packs the listing lacks: confirmed one by one before they leave
	// the index (MED 4, 0.63). lost are the blobs backups use that the index
	// has only in such a pack.
	indexed := make([]ID, 0, len(packs))
	for p := range packs {
		indexed = append(indexed, p)
	}
	gone, err := r.gonePacks(ctx, onDisk, indexed)
	if err != nil {
		return nil, err
	}
	lost := map[BlobHandle]bool{}
	for p := range gone {
		for _, b := range packs[p].blobs {
			if h := (BlobHandle{Type: b.Type, ID: b.ID}); used[h] {
				lost[h] = true
			}
		}
	}

	var deletePacks []ID
	var keep []indexPack
	var repack []ID
	for _, p := range onDisk {
		pi := packs[p]
		if pi == nil {
			// Not in the index: usually what an interrupted backup left. But
			// an index file lost or deleted by hand takes its packs out of
			// the index too, and they may hold the only copy of data backups
			// use (B5, 0.59): such a pack is verified and indexed again. So
			// is one holding a copy of data the index has only in a pack
			// that is gone.
			switch blobs, verdict := r.neededUnindexed(ctx, p, used, gone); verdict {
			case unindexedRestore:
				say("pack %s was not in the index but holds data backups use: indexed again", p.Short())
				keep = append(keep, indexPack{ID: p, Blobs: blobs})
				st.PacksRestored++
				for _, b := range blobs {
					delete(lost, BlobHandle{Type: b.Type, ID: b.ID})
				}
				continue
			case unindexedUnchecked:
				say("pack %s is not in the index, may hold data backups use and could not be verified now: left as it is", p.Short())
				st.PacksUnchecked++
				continue
			}
		}
		switch {
		case pi == nil:
			deletePacks = append(deletePacks, p) // in no index
			st.PacksUnindexed++
			if size, err := r.be.Size(ctx, packName(p)); err == nil && size > 0 {
				// Not in the index (a backup that failed on a full storage
				// leaves many, #98): its size comes from the storage.
				st.BytesUnindexed += uint64(size)
				st.BytesFreed += uint64(size)
			}
		case pi.usedBytes == 0:
			deletePacks = append(deletePacks, p) // fully unused
			st.BytesFreed += pi.totalBytes
		case float64(pi.totalBytes-pi.usedBytes)/float64(pi.totalBytes) >= opts.RepackUnusedRatio && opts.NoRepack:
			// Delete only: the used data inside this pack stays where it is.
			keep = append(keep, indexPack{ID: p, Blobs: pi.blobs})
			st.BytesRemaining += pi.totalBytes
			st.PacksPartlyUsed++
			st.BytesUnusedKept += pi.totalBytes - pi.usedBytes
		case float64(pi.totalBytes-pi.usedBytes)/float64(pi.totalBytes) >= opts.RepackUnusedRatio:
			repack = append(repack, p)
		default:
			keep = append(keep, indexPack{ID: p, Blobs: pi.blobs})
			st.BytesRemaining += pi.totalBytes
		}
	}
	// Data backups use that is only in packs the storage no longer has: the
	// new index would drop it silently, and another pack may still hold a
	// copy the index does not show (M-N6), which deleting or repacking that
	// pack would destroy. Repair is the step for lost data: it takes the
	// missing packs out of the index and names the backups that need them.
	if len(lost) > 0 {
		var names []string
		for p := range gone {
			names = append(names, p.Short())
		}
		sort.Strings(names)
		if len(names) > 5 {
			names = append(names[:5], "…")
		}
		return nil, fmt.Errorf("%d blocks that backups use are indexed only in %d data packs the storage no longer has (%s): nothing was pruned, so that no other copy of them is deleted; run a data check and repair, which takes the missing packs out of the index and names the backups that need them", len(lost), len(gone), strings.Join(names, ", "))
	}
	// A gone pack whose data no backup uses leaves the index even when
	// nothing else changes: a new backup would otherwise reuse its blobs.
	if st.PacksGone = len(gone); st.PacksGone > 0 {
		say("%d data packs in the index are no longer on the storage and hold no data backups use: they leave the index", st.PacksGone)
	}
	if opts.DryRun {
		for _, p := range repack {
			pi := packs[p]
			st.BytesFreed += pi.totalBytes - pi.usedBytes
			st.BytesRemaining += pi.usedBytes
		}
		st.PacksDeleted = len(deletePacks)
		st.PacksRepacked = len(repack)
		return st, nil
	}
	// A pack indexed again needs the new index written even when nothing
	// goes.
	if len(deletePacks) == 0 && len(repack) == 0 && st.PacksRestored == 0 && st.PacksGone == 0 {
		say("nothing to prune")
		return st, nil
	}

	// Copy used blobs out of packs that are mostly garbage: the used blobs
	// of a pack in as few ranged reads as possible, several packs at a time
	// on an object store (one request per blob took over two hours for
	// 1,013 packs on a slow provider, #38). A pack that still cannot be read
	// after the backend's retries stays as it is, with none of its blobs
	// copied, and the next prune tries again: one slow read used to fail the
	// whole prune.
	say("repacking %d packs", len(repack))
	type fetched struct {
		p     ID
		blobs []PackedBlob
		data  [][]byte
		err   error
	}
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan ID)
	results := make(chan fetched)
	var wg sync.WaitGroup
	// Each worker holds the used data of one pack: at most repackMemory in
	// all (large packs are read one at a time).
	workers := max(1, min(r.Concurrency(), repackMemory/max(r.cfg.PackSize, 1), len(repack)))
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p := range jobs {
				blobs, data, err := r.fetchUsed(rctx, p, packs[p].blobs, used)
				select {
				case results <- fetched{p, blobs, data, err}:
				case <-rctx.Done():
					return
				}
			}
		}()
	}
	go func() {
		defer close(jobs)
		for _, p := range repack {
			select {
			case jobs <- p:
			case <-rctx.Done():
				return
			}
		}
	}()
	go func() {
		wg.Wait()
		close(results)
	}()
	handled := map[ID]bool{}
	repacked := map[BlobHandle]bool{} // blobs copied into new packs
	stopped, inARow, step := false, 0, max(len(repack)/10, 1)
	skip := func(p ID, err error) {
		pi := packs[p]
		keep = append(keep, indexPack{ID: p, Blobs: pi.blobs})
		st.BytesRemaining += pi.totalBytes
		st.PacksSkipped++
		if st.SkipReason == "" && err != nil {
			st.SkipReason = fmt.Sprintf("repack %s: %v", p.Short(), err)
		}
	}
	for f := range results {
		if stopped {
			continue // drained: these packs stay as they are
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		handled[f.p] = true
		if f.err != nil {
			skip(f.p, f.err)
			if inARow++; inARow >= repackGiveUp {
				stopped = true
				cancel()
			}
			continue
		}
		inARow = 0
		for i, b := range f.blobs {
			if err := r.addStoredBlob(ctx, b.Type, b.ID, f.data[i], b.Raw); err != nil {
				return nil, err
			}
			repacked[BlobHandle{Type: b.Type, ID: b.ID}] = true
			st.BlobsRepacked++
			st.BytesRemaining += uint64(b.Length)
		}
		pi := packs[f.p]
		st.BytesFreed += pi.totalBytes - pi.usedBytes
		st.PacksRepacked++
		deletePacks = append(deletePacks, f.p)
		if n := len(handled); n%step == 0 && n < len(repack) {
			say("repacked %d of %d packs", n, len(repack))
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	for _, p := range repack {
		if !handled[p] {
			skip(p, nil) // after repackGiveUp failures in a row
		}
	}
	if st.PacksSkipped > 0 {
		say("%d packs could not be read and stay as they are: %s", st.PacksSkipped, st.SkipReason)
	}

	// Everything backups use that the old index lists must be in the new one
	// (kept packs plus repacked blobs): otherwise deleting the old index files
	// and packs below would lose it. This is checked before anything is
	// written or deleted, so a bug in the steps above ends in an error and
	// not in lost data.
	inNew := map[BlobHandle]bool{}
	for _, kp := range keep {
		for _, b := range kp.Blobs {
			inNew[BlobHandle{Type: b.Type, ID: b.ID}] = true
		}
	}
	for h := range repacked {
		inNew[h] = true
	}
	missing := 0
	for h := range used {
		if inNew[h] {
			continue
		}
		if l, ok := r.idx.Lookup(h); ok && !gone[l.Pack] {
			missing++
		}
	}
	if missing > 0 {
		return nil, fmt.Errorf("prune stopped before deleting anything: %d blocks that backups use would not be in the new index (this is a bug; run a data check and report it)", missing)
	}

	// Write the new index: kept packs plus the repacked ones (Flush writes
	// those), then drop the old index files and the obsolete packs.
	if err := r.Flush(ctx); err != nil {
		return nil, err
	}
	// Nothing is deleted once the exclusive lock was lost: a backup may
	// have started meanwhile and rely on the packs about to go.
	if err := r.lockErr(); err != nil {
		return nil, err
	}
	// Index files are named by their content, so a new file can have the
	// same name as an old one; those must not be deleted below.
	written := map[string]bool{}
	names, err := r.saveIndexFiles(ctx, keep)
	if err != nil {
		return nil, err
	}
	for _, n := range names {
		written[n] = true
	}
	var oldGone []string
	for _, n := range oldIndexes {
		// Also the index files Flush wrote above: with the same content as an
		// old file they have the same name.
		if written[n] || r.wroteObject(n) {
			continue
		}
		oldGone = append(oldGone, n)
	}
	if err := r.removeObjects(ctx, oldGone, func(n string, err error) error {
		return fmt.Errorf("remove %s: %w", n, err)
	}); err != nil {
		return nil, err
	}
	say("deleting %d packs", len(deletePacks))
	var packGone []string
	for _, p := range deletePacks {
		// A pack this prune wrote is in its new index. It can also be on the
		// list: an interrupted prune left the same pack (packs are named by
		// their content, and an unencrypted one is the same bytes every time)
		// without an index entry, so it counted as garbage until the repack
		// wrote it again.
		if r.wroteObject(packName(p)) {
			continue
		}
		packGone = append(packGone, packName(p))
	}
	if err := r.removeObjects(ctx, packGone, func(n string, err error) error {
		return fmt.Errorf("remove pack %s: %w", n[strings.LastIndex(n, "/")+1:][:8], err)
	}); err != nil {
		return nil, err
	}
	st.PacksDeleted += len(packGone)
	st.PacksDeleted = max(st.PacksDeleted-st.PacksRepacked, 0) // reported separately

	// Reload the in-memory index from what is now on disk.
	r.mu.Lock()
	r.idx = newIndex()
	r.mu.Unlock()
	r.indexMu.Lock()
	r.indexFiles = map[string]bool{}
	r.indexMu.Unlock()
	if err := r.loadIndex(ctx, nil); err != nil {
		return nil, err
	}
	return st, nil
}

// removeObjects deletes the named objects, several at a time: on a storage a
// round trip away one delete after another took, for thousands of packs,
// longer than the rest of the prune. A missing object is not an error. The
// first failure stops the others from starting; errFmt words it.
func (r *Repository) removeObjects(ctx context.Context, names []string, errFmt func(name string, err error) error) error {
	workers := min(max(r.ReadConcurrency(), r.Concurrency()), len(names))
	if workers < 1 {
		return nil
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		mu       sync.Mutex
		firstErr error
		wg       sync.WaitGroup
	)
	jobs := make(chan string)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := range jobs {
				if err := backend.RemoveQuiet(ctx, r.be, n); err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = errFmt(n, err)
						cancel()
					}
					mu.Unlock()
				}
			}
		}()
	}
feed:
	for _, n := range names {
		select {
		case jobs <- n:
		case <-ctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	return firstErr
}

// addStoredBlob appends an already encoded blob to the current pack,
// bypassing deduplication against the index (used by repacking, where the
// blob is indexed in a pack that is about to be deleted).
func (r *Repository) addStoredBlob(ctx context.Context, t BlobType, id ID, stored []byte, raw uint32) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	h := BlobHandle{Type: t, ID: id}
	if _, ok := r.pending[h]; ok {
		return nil
	}
	r.pack.add(t, id, stored, int(raw))
	r.pending[h] = struct{}{}
	if r.pack.len() >= r.cfg.PackSize {
		return r.flushPackLocked(ctx)
	}
	return nil
}
