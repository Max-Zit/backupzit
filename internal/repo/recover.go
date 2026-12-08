package repo

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
)

// Recovering the data of an interrupted backup (#151). A file backup stores
// a folder's listing (its tree) once the folder is finished, the snapshot
// only at the very end: a run cut off before that leaves packs, often index
// files, and no restore point. Its finished folders are trees that no other
// tree names as a subtree and that no snapshot reaches: the highest folders
// it completed (the roots found here). Their files whose data is all in the
// repository can be restored or kept as one added snapshot.
//
// Only file trees are recovered: disk images and virtual machines keep
// their data in block maps that only the snapshot names, so nothing of an
// interrupted image or VM backup can be found this way (counted in
// RecoverResult.MapBlobs). Nothing is ever deleted or rewritten: the dry run
// and the restore read only, the save adds trees, one snapshot and a new
// index file for the packs no index named.

// RecoverOptions control RecoverPartial.
type RecoverOptions struct {
	// Verify reads every pack that no index file names whole and checks
	// every blob in it, instead of trusting its header. Needed before
	// SaveRecovered, which indexes these packs: an index names only
	// verified data (see RebuildIndex).
	Verify bool
	// Names is how many entries of each root are listed (default 5),
	// Incomplete how many incomplete files (default 20).
	Names, Incomplete int
}

// RecoveredRoot is one finished folder of an interrupted backup.
type RecoveredRoot struct {
	Tree ID
	// Name is the folder the root gets in a restore or the saved snapshot:
	// "recovered-" and the start of the tree ID (the real name was in the
	// parent folder's listing, which was never written).
	Name string
	// Folders, Files and Bytes count what can be restored below the root
	// (the root itself not counted as a folder).
	Folders, Files, Bytes uint64
	// IncompleteFiles are files whose data is not all in the repository
	// (left out); Incomplete lists the first of them, relative to the root.
	IncompleteFiles uint64
	Incomplete      []string
	// UnreadableFolders are folders whose listing cannot be read (left out
	// with everything below them).
	UnreadableFolders uint64
	// FirstNames are the first entries of the root folder.
	FirstNames []string
}

// RecoverResult is what RecoverPartial found.
type RecoverResult struct {
	// UnindexedPacks are packs that no index file names, whose blobs were
	// added to the index in memory (nothing was written).
	UnindexedPacks int
	// DamagedPacks are unindexed packs that cannot be used (header or,
	// with Verify, content damaged), with the reason; skipped.
	DamagedPacks []string
	// MapBlobs counts the block-map blobs (disk image and VM data) in the
	// unindexed packs: not recoverable without their snapshot.
	MapBlobs int
	// Trees is the number of folder listings read, UnreadableTrees those
	// that could not be read.
	Trees, UnreadableTrees int
	Roots                  []RecoveredRoot
	// OtherLock describes a live lock of another client (a backup may be
	// running: its packs then look like those of an interrupted one).
	OtherLock string
	// Verified: the unindexed packs were verified (RecoverOptions.Verify).
	Verified bool

	r          *Repository
	unreadable map[ID]bool
	recovered  map[ID][]PackedBlob // unindexed packs used, with their header
}

// treeInfo is what the recovery keeps of each folder listing: no names, so
// that a repository with millions of folders fits in memory. The names
// shown are read again for the roots only.
type treeInfo struct {
	subs       []ID
	files      uint64 // complete files
	bytes      uint64 // of the complete files
	incomplete uint64
}

// treeAgg sums a folder and everything below it.
type treeAgg struct {
	folders, files, bytes, incomplete, unreadable uint64
}

// treeIDs returns the IDs of all folder listings the index knows.
func (x *Index) treeIDs() []ID {
	x.mu.RLock()
	defer x.mu.RUnlock()
	var out []ID
	for h := range x.blobs {
		if h.Type == TreeBlob {
			out = append(out, h.ID)
		}
	}
	return out
}

// heldLockName is the lock this value holds when it holds exactly one.
func (r *Repository) heldLockName() (string, int) {
	r.locksMu.Lock()
	defer r.locksMu.Unlock()
	for l := range r.locks {
		return l.name, len(r.locks)
	}
	return "", 0
}

// otherLiveLock describes a live lock of another client, shared or not.
func (r *Repository) otherLiveLock(ctx context.Context) (string, error) {
	name, _ := r.heldLockName()
	return r.conflicting(ctx, true, name)
}

// addUnindexedPacks adds the packs no index names to the index in memory,
// from their headers (or, with verify, from the whole pack). Damaged ones
// are listed and skipped; any other error (the storage) fails, as in
// recoverIndex.
func (r *Repository) addUnindexedPacks(ctx context.Context, res *RecoverResult, verify bool) error {
	packs, err := r.ListPacks(ctx)
	if err != nil {
		return fmt.Errorf("list packs: %w", err)
	}
	indexed := r.idx.Packs()
	if len(packs) == 0 && len(indexed) > 0 {
		return fmt.Errorf("the storage lists no data packs at all although the index names %d: a folder may be missing or not mounted", len(indexed))
	}
	sort.Slice(packs, func(i, j int) bool { return packs[i].String() < packs[j].String() })
	for _, p := range packs {
		if _, ok := indexed[p]; ok {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		var blobs []PackedBlob
		var damaged string
		if verify {
			everyTryDamaged := true
			err := Tries(ctx, 0, func() (err error) {
				blobs, err = r.verifyPack(ctx, p)
				if !errors.Is(err, ErrPackDamaged) {
					everyTryDamaged = false
				}
				return err
			})
			switch {
			case err == nil:
			case errors.Is(err, ErrPackGone):
				continue // gone since the listing: nothing to recover
			case errors.Is(err, ErrPackDamaged) && everyTryDamaged:
				damaged = err.Error()
			default:
				return fmt.Errorf("pack %s could not be verified (try again): %w", p.Short(), err)
			}
		} else {
			blobs, err = r.ReadPackHeader(ctx, p)
			switch {
			case err == nil:
			case ctx.Err() != nil:
				return ctx.Err()
			case errors.Is(err, errPackHeader):
				damaged = err.Error()
			default:
				size, serr := r.be.Size(ctx, packName(p))
				switch {
				case errors.Is(serr, backend.ErrNotFound):
					continue
				case serr == nil && size < packTrailerLen:
					damaged = fmt.Sprintf("pack %s: only %d bytes", p.Short(), size)
				default:
					return fmt.Errorf("read the header of pack %s: %w", p.Short(), err)
				}
			}
		}
		if damaged != "" {
			res.DamagedPacks = append(res.DamagedPacks, damaged)
			continue
		}
		res.UnindexedPacks++
		for _, b := range blobs {
			if b.Type == MapBlob {
				res.MapBlobs++
			}
		}
		r.idx.addRecoveredPack(p, blobs)
		res.recovered[p] = blobs
	}
	return nil
}

// fileComplete reports whether all data of a file is in the index.
func (r *Repository) fileComplete(n *Node) bool {
	for _, c := range n.Content {
		if !r.idx.Has(BlobHandle{Type: DataBlob, ID: c}) {
			return false
		}
	}
	return true
}

// RecoverPartial finds the finished folders of interrupted file backups
// (see the comment at the top of this file). It writes nothing: packs no
// index names are added to the index in memory only (they are not reused
// by a backup through this value, as for a damaged index). The caller
// should hold a shared lock, so that no prune removes packs meanwhile.
func (r *Repository) RecoverPartial(ctx context.Context, o RecoverOptions) (*RecoverResult, error) {
	if o.Names <= 0 {
		o.Names = 5
	}
	if o.Incomplete <= 0 {
		o.Incomplete = 20
	}
	res := &RecoverResult{r: r, unreadable: map[ID]bool{}, recovered: map[ID][]PackedBlob{}, Verified: o.Verify}
	other, err := r.otherLiveLock(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the repository locks: %w", err)
	}
	res.OtherLock = other
	if err := r.addUnindexedPacks(ctx, res, o.Verify); err != nil {
		return nil, err
	}

	// Every folder listing, read a few at a time on an object store.
	ids := r.idx.treeIDs()
	sort.Slice(ids, func(i, j int) bool { return ids[i].String() < ids[j].String() })
	infos := make(map[ID]*treeInfo, len(ids))
	var mu sync.Mutex
	workers := 1
	if r.Concurrency() > 1 {
		workers = blobReaders
	}
	err = forEach(ctx, workers, len(ids), func(ctx context.Context, i int) error {
		t, err := r.LoadTree(ctx, ids[i])
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			mu.Lock()
			res.unreadable[ids[i]] = true
			mu.Unlock()
			return nil
		}
		ti := &treeInfo{}
		for j := range t.Nodes {
			n := &t.Nodes[j]
			switch n.Type {
			case NodeDir:
				if n.Subtree != nil {
					ti.subs = append(ti.subs, *n.Subtree)
				}
			case NodeFile:
				if r.fileComplete(n) {
					ti.files++
					ti.bytes += n.Size
				} else {
					ti.incomplete++
				}
			}
		}
		mu.Lock()
		infos[ids[i]] = ti
		mu.Unlock()
		return nil
	})
	if err != nil {
		return nil, err
	}
	res.Trees = len(infos)
	res.UnreadableTrees = len(res.unreadable)

	// What other listings and the snapshots reach is not a root.
	referenced := map[ID]bool{}
	for _, ti := range infos {
		for _, s := range ti.subs {
			referenced[s] = true
		}
	}
	sns, _, err := r.ListReadableSnapshots(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the snapshots: %w", err)
	}
	reached := map[ID]bool{}
	// A root saved before is in a snapshot of its own as recovered-<id>,
	// stored without its incomplete files (another tree): it is not
	// offered again.
	saved := map[string]bool{}
	var queue []ID
	for _, sn := range sns {
		if slices.Contains(sn.Tags, RecoveredTags[0]) {
			if t, err := r.LoadTree(ctx, sn.Tree); err == nil {
				for _, n := range t.Nodes {
					saved[n.Name] = true
				}
			}
		}
		if !reached[sn.Tree] {
			reached[sn.Tree] = true
			queue = append(queue, sn.Tree)
		}
	}
	for len(queue) > 0 {
		id := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		ti := infos[id]
		if ti == nil {
			continue
		}
		for _, s := range ti.subs {
			if !reached[s] {
				reached[s] = true
				queue = append(queue, s)
			}
		}
	}

	memo := map[ID]treeAgg{}
	var agg func(id ID) treeAgg
	agg = func(id ID) treeAgg {
		if a, ok := memo[id]; ok {
			return a
		}
		ti := infos[id]
		var a treeAgg
		if ti == nil {
			a.unreadable = 1
			memo[id] = a
			return a
		}
		a.files, a.bytes, a.incomplete = ti.files, ti.bytes, ti.incomplete
		for _, s := range ti.subs {
			if infos[s] == nil {
				a.unreadable++
				continue
			}
			sa := agg(s)
			a.folders += 1 + sa.folders
			a.files += sa.files
			a.bytes += sa.bytes
			a.incomplete += sa.incomplete
			a.unreadable += sa.unreadable
		}
		memo[id] = a
		return a
	}
	// The first incomplete files below a root, by their paths: only the
	// folders that hold some are read again.
	var incomplete func(t *Tree, prefix string, out *[]string, limit int) error
	incomplete = func(t *Tree, prefix string, out *[]string, limit int) error {
		for i := range t.Nodes {
			n := &t.Nodes[i]
			if len(*out) >= limit {
				return nil
			}
			if n.Type == NodeFile && !r.fileComplete(n) {
				*out = append(*out, path.Join(prefix, n.Name))
			}
		}
		for i := range t.Nodes {
			n := &t.Nodes[i]
			if len(*out) >= limit {
				return nil
			}
			if n.Type != NodeDir || n.Subtree == nil || infos[*n.Subtree] == nil || agg(*n.Subtree).incomplete == 0 {
				continue
			}
			st, err := r.LoadTree(ctx, *n.Subtree)
			if err != nil {
				return err
			}
			if err := incomplete(st, path.Join(prefix, n.Name), out, limit); err != nil {
				return err
			}
		}
		return nil
	}

	names := map[string]bool{}
	for _, id := range ids {
		ti := infos[id]
		if ti == nil || referenced[id] || reached[id] || saved["recovered-"+id.Short()] || saved["recovered-"+id.String()] {
			continue
		}
		a := agg(id)
		if a.files == 0 && a.folders == 0 && a.incomplete == 0 {
			continue // an empty listing (also the tree of an image backup)
		}
		name := "recovered-" + id.Short()
		if names[name] {
			name = "recovered-" + id.String()
		}
		names[name] = true
		root := RecoveredRoot{
			Tree: id, Name: name,
			Folders: a.folders, Files: a.files, Bytes: a.bytes,
			IncompleteFiles: a.incomplete, UnreadableFolders: a.unreadable,
		}
		t, err := r.LoadTree(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("folder %s: %w", name, err)
		}
		for i := range t.Nodes[:min(len(t.Nodes), o.Names)] {
			n := t.Nodes[i].Name
			if t.Nodes[i].Type == NodeDir {
				n += "/"
			}
			root.FirstNames = append(root.FirstNames, n)
		}
		if a.incomplete > 0 {
			if err := incomplete(t, "", &root.Incomplete, o.Incomplete); err != nil {
				return nil, fmt.Errorf("folder %s: %w", name, err)
			}
		}
		res.Roots = append(res.Roots, root)
	}
	sort.SliceStable(res.Roots, func(i, j int) bool { return res.Roots[i].Bytes > res.Roots[j].Bytes })
	return res, nil
}

// Leave reports whether a restore or the saved snapshot leaves the node
// out: a file whose data is not all in the repository, a folder whose
// listing cannot be read.
func (res *RecoverResult) Leave(n *Node) bool {
	switch n.Type {
	case NodeFile:
		return !res.r.fileComplete(n)
	case NodeDir:
		return n.Subtree != nil && (res.unreadable[*n.Subtree] || !res.r.idx.Has(BlobHandle{Type: TreeBlob, ID: *n.Subtree}))
	}
	return false
}

// RootNode is the folder entry of a root, for restoring it with the
// ordinary restore.
func (root *RecoveredRoot) RootNode() *Node {
	id := root.Tree
	return &Node{Name: root.Name, Type: NodeDir, Mode: uint32(fs.ModeDir | 0o755), ModTime: time.Now(), Subtree: &id}
}

// SaveRecoveredOptions describe the snapshot SaveRecovered adds.
type SaveRecoveredOptions struct {
	Hostname string
	Paths    []string
	Version  string // the agent's version
}

// RecoveredTags are the tags of a snapshot SaveRecovered adds.
var RecoveredTags = []string{"recovered", "incomplete"}

// SaveRecovered adds one snapshot holding the roots of res (from
// RecoverPartial with Verify) as folders recovered-<id>: files whose data
// is missing and unreadable folders are left out (the folders holding them
// are stored again without them). The packs no index named that the
// snapshot uses are listed in a new index file; no existing file is
// changed or removed. The caller holds a shared lock; the save is refused
// while another client holds one (a running backup's packs look like those
// of an interrupted one) and while the index has damaged files.
func (r *Repository) SaveRecovered(ctx context.Context, res *RecoverResult, o SaveRecoveredOptions) (*Snapshot, error) {
	switch {
	case res == nil || res.r != r:
		return nil, errors.New("no recovery result of this repository")
	case !res.Verified:
		return nil, errors.New("the packs to recover were not verified")
	case len(res.Roots) == 0:
		return nil, errors.New("nothing to recover")
	}
	if _, n := r.heldLockName(); n == 0 {
		return nil, errors.New("saving the recovered data needs a lock on the repository")
	}
	if err := r.errDamagedIndexFiles(); err != nil {
		return nil, err
	}
	if other, err := r.otherLiveLock(ctx); err != nil {
		return nil, fmt.Errorf("read the repository locks: %w", err)
	} else if other != "" {
		return nil, fmt.Errorf("another client uses the repository (%s): a running backup's data would look interrupted; nothing was saved, try again when it has finished", other)
	}

	// Folders with something left out are stored again without it.
	memo := map[ID]ID{}
	var filtered func(id ID) (ID, error)
	filtered = func(id ID) (ID, error) {
		if out, ok := memo[id]; ok {
			return out, nil
		}
		t, err := r.LoadTree(ctx, id)
		if err != nil {
			return ID{}, err
		}
		changed := false
		nodes := make([]Node, 0, len(t.Nodes))
		for _, n := range t.Nodes {
			if res.Leave(&n) {
				changed = true
				continue
			}
			if n.Type == NodeDir && n.Subtree != nil {
				sub, err := filtered(*n.Subtree)
				if err != nil {
					return ID{}, err
				}
				if sub != *n.Subtree {
					n.Subtree = &sub
					changed = true
				}
			}
			nodes = append(nodes, n)
		}
		out := id
		if changed {
			if out, err = r.SaveTree(ctx, &Tree{Nodes: nodes}); err != nil {
				return ID{}, err
			}
		}
		memo[id] = out
		return out, nil
	}
	now := time.Now().UTC()
	top := &Tree{}
	var stats SnapshotStats
	for i := range res.Roots {
		root := &res.Roots[i]
		id, err := filtered(root.Tree)
		if err != nil {
			return nil, fmt.Errorf("folder %s: %w", root.Name, err)
		}
		top.Nodes = append(top.Nodes, Node{Name: root.Name, Type: NodeDir, Mode: uint32(fs.ModeDir | 0o755), ModTime: now, Subtree: &id})
		stats.Files += root.Files
		stats.Dirs += root.Folders + 1
		stats.Bytes += root.Bytes
	}
	top.Sort()
	rootID, err := r.SaveTree(ctx, top)
	if err != nil {
		return nil, err
	}
	if err := r.Flush(ctx); err != nil {
		return nil, err
	}
	paths := o.Paths
	if len(paths) == 0 {
		paths = []string{"recovered"}
	}
	if s := res.IncompleteSummary(); s != "" {
		stats.Errors = []string{s}
	}
	sn := &Snapshot{Time: now, Hostname: o.Hostname, Paths: paths, Tags: append([]string(nil), RecoveredTags...), Tree: rootID, Stats: stats, ProgramVersion: o.Version}

	// The packs no index named that hold data of the snapshot: listed in a
	// new index file, so that it can be browsed, restored and kept by
	// prune like any other.
	used, err := r.BlobsOf(ctx, []*Snapshot{sn})
	if err != nil {
		return nil, fmt.Errorf("read the recovered snapshot back: %w", err)
	}
	need := map[ID]bool{}
	for h := range used {
		l, ok := r.idx.Lookup(h)
		if !ok {
			return nil, fmt.Errorf("blob %s of the recovered snapshot is not in the repository", h.ID.Short())
		}
		if _, rec := res.recovered[l.Pack]; rec {
			need[l.Pack] = true
		}
	}
	var list []indexPack
	for p := range need {
		list = append(list, indexPack{ID: p, Blobs: res.recovered[p]})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ID.String() < list[j].ID.String() })
	if len(list) > 0 {
		names, err := r.saveIndexFiles(ctx, list)
		if err != nil {
			return nil, err
		}
		for _, n := range names {
			r.noteIndexFile(n)
		}
	}
	if _, err := r.SaveSnapshot(ctx, sn); err != nil {
		return nil, err
	}
	return sn, nil
}

// IncompleteSummary is one line about what was left out, or "".
func (res *RecoverResult) IncompleteSummary() string {
	var inc, unr uint64
	for _, root := range res.Roots {
		inc += root.IncompleteFiles
		unr += root.UnreadableFolders
	}
	var parts []string
	if inc > 0 {
		parts = append(parts, fmt.Sprintf("%d files whose data did not reach the storage were left out", inc))
	}
	if unr > 0 {
		parts = append(parts, fmt.Sprintf("%d folders whose listing cannot be read were left out", unr))
	}
	return strings.Join(parts, "; ")
}
