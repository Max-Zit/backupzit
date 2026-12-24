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
	// Run keeps only the folders the recover notes attribute to this run
	// of the console; when the notes attribute none to it, none are kept
	// (never the folders no note names: they may be another job's). 0 (the
	// command line) keeps all folders.
	Run int64
}

// RecoveredRoot is one finished folder of an interrupted backup.
type RecoveredRoot struct {
	Tree ID
	// Name is "recovered-" and the start of the tree ID: the folder the root
	// gets in a restore or the saved snapshot when its real path is not
	// known (it was in the parent folder's listing, which was never
	// written, and no recover note names it).
	Name string
	// Comps is the root's real path as snapshot components ("C", "Users",
	// …), from the recover notes; Path the same for people. Empty: unknown.
	Comps []string
	Path  string
	// Top: the root is the whole file tree of the interrupted backup (it
	// finished every folder; only its snapshot is missing): its entries go
	// to the top of the saved snapshot, as in the backup. Path then lists
	// the backup's sources.
	Top bool
	// Run is the console run the notes attribute the root to (0: none).
	Run int64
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
	// NoteProblem: the recover notes could not be read (folders then keep
	// their recovered-<id> names).
	NoteProblem string

	notes      []*RecoverNote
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

// maxUnreadTrees: with more folder listings than this not readable the
// storage is gone, and trying each of the others would take hours.
const maxUnreadTrees = 20

// readTreeSure is LoadTree for a recovery that saves. A listing the
// storage does not hand over now is tried again; notNow then tells that
// it is not known to be damaged or gone (L6).
func (r *Repository) readTreeSure(ctx context.Context, id ID) (t *Tree, notNow bool, err error) {
	verdict := func() error { // nil: read, or known to be of no use
		t, err = r.LoadTree(ctx, id)
		if err == nil || !r.treeNotNow(ctx, id, err) {
			return nil
		}
		return err
	}
	if terr := Tries(ctx, 0, verdict); terr != nil {
		return nil, true, terr
	}
	if err != nil { // a corrupt download can be a one-off
		if t2, err2 := r.LoadTree(ctx, id); err2 == nil {
			return t2, false, nil
		}
	}
	return t, false, err
}

// treeNotNow tells whether err, from reading the listing id, only says that
// the storage did not hand it over: its pack is there and long enough, or
// the storage cannot even tell that.
func (r *Repository) treeNotNow(ctx context.Context, id ID, err error) bool {
	var se blobStorageError
	if !errors.As(err, &se) || errors.Is(err, backend.ErrNotFound) {
		return false
	}
	loc, ok := r.idx.Lookup(BlobHandle{Type: TreeBlob, ID: id})
	if !ok {
		return false
	}
	size, serr := r.be.Size(ctx, packName(loc.Pack))
	if errors.Is(serr, backend.ErrNotFound) {
		return false
	}
	return serr != nil || size >= int64(loc.Offset)+int64(loc.Length)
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
	// Listings the storage did not hand over now, only told apart for a
	// save: it removes the notes, so nothing could be recovered later (L6).
	notNow := map[ID]error{}
	errNotNow := func(err error) error {
		return fmt.Errorf("the storage did not hand over every folder listing; nothing was saved, try again later: %w", err)
	}
	err = forEach(ctx, workers, len(ids), func(ctx context.Context, i int) error {
		var t *Tree
		var later bool
		var err error
		if o.Verify {
			t, later, err = r.readTreeSure(ctx, ids[i])
		} else {
			t, err = r.LoadTree(ctx, ids[i])
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			mu.Lock()
			defer mu.Unlock()
			res.unreadable[ids[i]] = true
			if later {
				notNow[ids[i]] = err
				if len(notNow) > maxUnreadTrees {
					return errNotNow(err)
				}
			}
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
	savedTrees := map[ID]bool{}
	var queue []ID
	for _, sn := range sns {
		for _, id := range sn.RecoveredTrees {
			savedTrees[id] = true
		}
		if slices.Contains(sn.Tags, RecoveredTags[0]) && len(sn.RecoveredTrees) == 0 {
			// Saved by 0.72: the roots are the top folders, by name.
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

	// A listing a finished backup holds is not part of the interrupted one.
	for id, err := range notNow {
		if !reached[id] {
			return nil, errNotNow(err)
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
		if ti == nil || referenced[id] || reached[id] || savedTrees[id] || saved["recovered-"+id.Short()] || saved["recovered-"+id.String()] {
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

	// Real paths and runs from the recover notes.
	if notes, _, err := r.RecoverNotes(ctx); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		res.NoteProblem = err.Error()
	} else {
		res.notes = notes
		if err := r.attributeRoots(ctx, res, infos, reached); err != nil && o.Verify {
			return nil, errNotNow(err)
		}
	}
	// A run's recovery takes only the folders its notes name: the
	// repository is shared by the agent's jobs, and a folder no note names
	// may come from another job, a command line backup or a dismissed run
	// (0.73 review L2). Only the command line without a run takes them.
	if o.Run != 0 {
		res.Roots = slices.DeleteFunc(res.Roots, func(root RecoveredRoot) bool { return root.Run != o.Run })
	}
	sort.SliceStable(res.Roots, func(i, j int) bool { return res.Roots[i].Bytes > res.Roots[j].Bytes })
	return res, nil
}

// RunNote is the newest recover note of run (nil: none).
func (res *RecoverResult) RunNote(run int64) *RecoverNote {
	for i := len(res.notes) - 1; i >= 0; i-- {
		if res.notes[i].Run == run {
			return res.notes[i]
		}
	}
	return nil
}

// maxNoteWalk bounds the folders walked up from a noted folder to its root.
const maxNoteWalk = 256

// maxNoteParents bounds the folders followed at one level of that walk;
// more mean the noted folder's tree lies in many folders by the same path
// (the walk then attributes nothing).
const maxNoteParents = 64

// attributeRoots gives the roots of res their real paths and runs from the
// recover notes. A noted folder is a root itself, or lies below one: the
// parent folders of a noted folder finished after the last note was
// written. Walking up from it, the names on the way are cut off its path.
// The error is that of a listing that could be read before and now not: a
// root may then lack its path and run.
func (r *Repository) attributeRoots(ctx context.Context, res *RecoverResult, infos map[ID]*treeInfo, reached map[ID]bool) (failed error) {
	if len(res.notes) == 0 || len(res.Roots) == 0 {
		return nil
	}
	rootIdx := make(map[ID]int, len(res.Roots))
	for i := range res.Roots {
		rootIdx[res.Roots[i].Tree] = i
	}
	// Every parent of a folder that no snapshot reaches (an unchanged folder
	// is in the last backup and in the interrupted one): folders with the
	// same content share one tree (all empty folders do), so a tree can lie
	// in several folders, also of other runs.
	parents := make(map[ID][]ID, len(infos))
	for id, ti := range infos {
		if reached[id] {
			continue
		}
		for _, s := range ti.subs {
			if ps := parents[s]; len(ps) == 0 || ps[len(ps)-1] != id {
				parents[s] = append(ps, id)
			}
		}
	}
	trees := map[ID]*Tree{}
	hasChild := func(p, child ID, name string) bool {
		t, ok := trees[p]
		if !ok {
			var err error
			if err = Tries(ctx, 0, func() (err error) { t, err = r.LoadTree(ctx, p); return err }); err != nil {
				t, failed = nil, err
			}
			trees[p] = t
		}
		if t == nil {
			return false
		}
		for _, n := range t.Nodes {
			if n.Type == NodeDir && n.Subtree != nil && *n.Subtree == child && n.Name == name {
				return true
			}
		}
		return false
	}
	attribute := func(root *RecoveredRoot, note *RecoverNote, comps []string) {
		root.Run = note.Run
		if len(comps) == 0 {
			root.Comps, root.Top = []string{}, true
			root.Path = strings.Join(note.Paths, ", ")
			return
		}
		root.Comps = slices.Clone(comps)
		root.Path = DisplayPath(comps)
	}
	// Roots a note names themselves first (newest notes first: theirs win);
	// a root one run's note names is never given to another run by a walk.
	for i := len(res.notes) - 1; i >= 0; i-- {
		note := res.notes[i]
		for _, f := range note.Folders {
			if k, ok := rootIdx[f.Tree]; ok && res.Roots[k].Run == 0 && res.Roots[k].Comps == nil {
				attribute(&res.Roots[k], note, f.Comps)
			}
		}
	}
	// Then the roots above a noted folder: walking up, each folder must
	// hold the one below under the name the note's path gives it, and the
	// root reached is attributed only when it is the only one (a tree that
	// lies in several folders by the same path, as an empty folder, could
	// belong to another run's root). An empty noted folder says nothing
	// about where it lies.
	for i := len(res.notes) - 1; i >= 0; i-- {
		note := res.notes[i]
		for _, f := range note.Folders {
			if ti := infos[f.Tree]; ti == nil || (len(ti.subs) == 0 && ti.files == 0 && ti.incomplete == 0) {
				continue
			}
			if _, ok := rootIdx[f.Tree]; ok {
				continue // done above
			}
			found, depth := -1, 0
			ambiguous := false
			level := []ID{f.Tree}
			for j := 0; j < len(f.Comps) && j < maxNoteWalk && len(level) > 0 && !ambiguous; j++ {
				name := f.Comps[len(f.Comps)-1-j]
				var next []ID
				seen := map[ID]bool{}
				for _, cur := range level {
					for _, p := range parents[cur] {
						if seen[p] || !hasChild(p, cur, name) {
							continue
						}
						seen[p] = true
						next = append(next, p)
					}
				}
				if len(next) > maxNoteParents {
					ambiguous = true
					break
				}
				for _, p := range next {
					if k, ok := rootIdx[p]; ok {
						if found >= 0 && found != k {
							ambiguous = true
						}
						found, depth = k, j+1
					}
				}
				level = next
			}
			if ambiguous || found < 0 {
				continue
			}
			if root := &res.Roots[found]; root.Run == 0 && root.Comps == nil {
				attribute(root, note, f.Comps[:len(f.Comps)-depth])
			}
		}
	}
	return failed
}

// DisplayPath writes snapshot path components as the path they came from:
// C:\Users\…, \\server\share\…, /home/….
func DisplayPath(comps []string) string {
	switch {
	case len(comps) == 0:
		return ""
	case len(comps[0]) == 1 && comps[0][0] >= 'A' && comps[0][0] <= 'Z':
		return comps[0] + `:\` + strings.Join(comps[1:], `\`)
	case comps[0] == "UNC" && len(comps) >= 3:
		return `\\` + strings.Join(comps[1:], `\`)
	}
	return "/" + strings.Join(comps, "/")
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
	// Tags are added before RecoveredTags (the job's, so that its retention
	// counts and removes the snapshot like its other backups).
	Tags []string
	// Time of the snapshot (zero: now), e.g. when the interrupted run
	// started.
	Time time.Time
	// Run: the recover notes of this console run are removed after the
	// save, with those of the runs the saved folders belong to.
	Run int64
}

// PlainComps tells whether comps is a non-empty path of plain names (no
// "..", no separators): safe to place in a tree or below a folder.
func PlainComps(comps []string) bool {
	if len(comps) == 0 {
		return false
	}
	for _, c := range comps {
		if c == "" || c == "." || c == ".." || strings.ContainsAny(c, "/\\\x00") || strings.HasSuffix(c, ":") {
			return false
		}
	}
	return true
}

// recoveredDir builds the folders of a recovered snapshot.
type recoveredDir struct {
	kids map[string]*recoveredDir
	leaf *Node // a recovered folder or entry (no kids then)
}

// free tells whether the path comps can take an entry: plain names, not
// taken, not inside or above another one.
func (d *recoveredDir) free(comps []string) bool {
	if !PlainComps(comps) {
		return false
	}
	cur := d
	for _, c := range comps {
		if cur.leaf != nil {
			return false
		}
		if cur = cur.kids[c]; cur == nil {
			return true
		}
	}
	return false // the path exists already
}

// placeNode puts n at the path comps (free checked).
func (d *recoveredDir) placeNode(comps []string, n Node) {
	cur := d
	for _, c := range comps {
		next := cur.kids[c]
		if next == nil {
			if cur.kids == nil {
				cur.kids = map[string]*recoveredDir{}
			}
			next = &recoveredDir{}
			cur.kids[c] = next
		}
		cur = next
	}
	cur.leaf = &n
}

// place puts the folder tree at the path comps; false when the path is
// empty, not a plain name or taken (by a root, or inside or above one).
func (d *recoveredDir) place(comps []string, tree ID, now time.Time) bool {
	if !d.free(comps) {
		return false
	}
	d.placeNode(comps, Node{Type: NodeDir, Mode: uint32(fs.ModeDir | 0o755), ModTime: now, Subtree: &tree})
	return true
}

// placeTop puts the entries of a recovered snapshot root (the interrupted
// run had finished all its folders, only its snapshot is missing) at the
// top, where its backup has them; false when a name is taken.
func (d *recoveredDir) placeTop(t *Tree) bool {
	if len(t.Nodes) == 0 {
		return false
	}
	for _, n := range t.Nodes {
		if !d.free([]string{n.Name}) {
			return false
		}
	}
	for _, n := range t.Nodes {
		d.placeNode([]string{n.Name}, n)
	}
	return true
}

// save stores the folders above the recovered ones and returns the top.
func (d *recoveredDir) save(ctx context.Context, r *Repository, now time.Time) (ID, error) {
	t := &Tree{}
	for name, k := range d.kids {
		if k.leaf != nil {
			n := *k.leaf
			n.Name = name
			t.Nodes = append(t.Nodes, n)
			continue
		}
		sub, err := k.save(ctx, r, now)
		if err != nil {
			return ID{}, err
		}
		t.Nodes = append(t.Nodes, Node{Name: name, Type: NodeDir, Mode: uint32(fs.ModeDir | 0o755), ModTime: now, Subtree: &sub})
	}
	t.Sort()
	return r.SaveTree(ctx, t)
}

// RecoveredTags are the tags of a snapshot SaveRecovered adds.
var RecoveredTags = []string{"recovered", "incomplete"}

// SaveRecovered adds one snapshot holding the roots of res (from
// RecoverPartial with Verify) under their real paths, or as folders
// recovered-<id> where the path is not known: files whose data is missing
// and unreadable folders are left out (the folders holding them are stored
// again without them). The packs no index named that the snapshot uses are
// listed in a new index file; no existing data file is changed or removed
// (only the recover notes of the saved runs). The caller holds a shared
// lock; the save is refused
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
	// Roots with a known path go where a backup puts that folder (C, Users,
	// …), the others to the top as recovered-<id>; a path taken already, or
	// inside or above another root, falls back to the name too.
	top := &recoveredDir{}
	var stats SnapshotStats
	var trees []ID
	for i := range res.Roots {
		root := &res.Roots[i]
		id, err := filtered(root.Tree)
		if err != nil {
			return nil, fmt.Errorf("folder %s: %w", root.Name, err)
		}
		placed := false
		if root.Top {
			t, err := r.LoadTree(ctx, id)
			if err != nil {
				return nil, fmt.Errorf("folder %s: %w", root.Name, err)
			}
			placed = top.placeTop(t)
		} else {
			placed = top.place(root.Comps, id, now)
		}
		if !placed {
			top.place([]string{root.Name}, id, now)
		}
		trees = append(trees, root.Tree)
		stats.Files += root.Files
		stats.Dirs += root.Folders + 1
		stats.Bytes += root.Bytes
	}
	rootID, err := top.save(ctx, r, now)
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
	when := now
	if !o.Time.IsZero() {
		when = o.Time.UTC()
	}
	tags := append(slices.Clone(o.Tags), RecoveredTags...)
	sn := &Snapshot{Time: when, Hostname: o.Hostname, Paths: paths, Tags: tags, Tree: rootID, Stats: stats, ProgramVersion: o.Version, RecoveredTrees: trees}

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
	// The snapshot keeps the data now: the notes of its runs go (a note
	// left behind only expires a few days later).
	runs := map[int64]bool{}
	if o.Run != 0 {
		runs[o.Run] = true
	}
	for _, root := range res.Roots {
		if root.Run != 0 {
			runs[root.Run] = true
		}
	}
	for _, n := range res.notes {
		if runs[n.Run] {
			_ = r.be.Remove(ctx, n.Name)
		}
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
