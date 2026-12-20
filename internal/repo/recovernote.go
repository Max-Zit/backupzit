package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
)

// Recover notes (#151 part 2). A file backup writes, every few minutes
// while it runs, a small file into recover/ that lists the folders it has
// finished whose parent folder is not finished yet: their source path and
// tree. The run is interrupted by definition when the notes matter, so they
// are on the storage, written with the packs, not only reported to the
// console. They are encrypted like snapshots (no plain paths on the
// storage) and named by the hash of their content, so that no file is ever
// rewritten (hardened repositories, S3 Object Lock).
//
// They serve two things:
//   - recovering the data of the interrupted run (RecoverPartial) names its
//     folders by their real path instead of recovered-<id>, and knows which
//     run they belong to;
//   - prune keeps what the notes name (the folders and the data of their
//     complete files) for RecoverGrace after a note was written, so that a
//     prune right after the failed run (the automatic one after the next
//     successful backup) does not delete what could still be recovered.
//
// A successful backup removes its notes when its snapshot is saved, a
// recovery when it has saved what it found, and dismissing the offer in the
// console removes them too. Prune removes notes older than RecoverGrace, so
// they never keep space for longer, also when nobody looks at them.

// RecoverGrace is how long prune keeps the data the notes of an
// interrupted backup name, from when the note was written.
const RecoverGrace = 7 * 24 * time.Hour

// recoverClockSlack: a note written further ahead than this (a clock far
// off) counts as expired, so that no clock can keep data forever.
const recoverClockSlack = 24 * time.Hour

// recoverNoteDir holds the notes; maxRecoverNoteSize bounds one note.
const (
	recoverNoteDir     = "recover"
	maxRecoverNoteSize = 16 << 20
)

// MaxNotedFolders caps the folders one note lists (a folder with very many
// finished subfolders); folders beyond it keep the recovered-<id> name.
const MaxNotedFolders = 20000

// NotedFolder is a finished folder of a running backup: its path as the
// components of the snapshot tree ("C", "Users", …; see
// fsutil.SnapshotComponents) and its tree.
type NotedFolder struct {
	Comps []string `json:"comps"`
	Tree  ID       `json:"tree"`
}

// RecoverNote is one note of a running file backup.
type RecoverNote struct {
	// Run and Job are the console's run and job (0 from the command line).
	Run      int64     `json:"run"`
	Job      int64     `json:"job,omitempty"`
	Hostname string    `json:"hostname,omitempty"`
	Paths    []string  `json:"paths,omitempty"`
	Started  time.Time `json:"started"`
	Written  time.Time `json:"written"`
	Seq      int       `json:"seq"`
	// Folders are the finished folders whose parent was not finished yet.
	Folders []NotedFolder `json:"folders"`
	// Name is the note's file on the storage.
	Name string `json:"-"`
}

// expired tells whether prune no longer keeps what the note names.
func (n *RecoverNote) expired(now time.Time) bool {
	return n.Written.IsZero() || now.Sub(n.Written) > RecoverGrace || n.Written.Sub(now) > recoverClockSlack
}

// Expired tells whether prune no longer keeps what the note names (the
// console deletes a repository without restore points only then).
func (n *RecoverNote) Expired(now time.Time) bool { return n.expired(now) }

// saveRecoverNote stores a note (its Written time is set now unless set).
func (r *Repository) saveRecoverNote(ctx context.Context, n *RecoverNote) (string, error) {
	if n.Written.IsZero() {
		n.Written = time.Now().UTC()
	}
	b, err := json.Marshal(n)
	if err != nil {
		return "", err
	}
	sealed := r.seal(b)
	name := recoverNoteDir + "/" + Hash(sealed).String()
	if err := r.be.Save(ctx, name, sealed); err != nil {
		return "", err
	}
	n.Name = name
	return name, nil
}

// RecoverNotes reads the notes on the storage. Files that are not notes of
// this repository (damaged, planted, another key) are skipped and named in
// bad; they are neither used nor deleted.
func (r *Repository) RecoverNotes(ctx context.Context) (notes []*RecoverNote, bad []string, err error) {
	names, err := r.be.List(ctx, recoverNoteDir)
	if errors.Is(err, backend.ErrNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	for _, name := range names {
		n, err := r.loadRecoverNote(ctx, name)
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			if errors.Is(err, backend.ErrNotFound) {
				continue // removed since the listing
			}
			// A note the storage could not hand over (not one that is
			// damaged or too large): what it names is not known, so
			// nothing that relies on the notes may go on (0.75 review S4).
			// Whether such an error is for good (one object the storage
			// will never serve) or passing cannot be told across the
			// storage types (a permission error may be the whole bucket or
			// share; folders and non-files are never listed): fail closed,
			// naming the file so that the administrator can remove it.
			var se noteStorageError
			if errors.As(err, &se) && !errors.Is(err, backend.ErrTooLarge) {
				return nil, nil, fmt.Errorf("the recover note %s cannot be read (if this keeps failing, remove that file from the storage: it only keeps an interrupted backup's data for a recovery): %w", name, se.err)
			}
			bad = append(bad, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		notes = append(notes, n)
	}
	sort.Slice(notes, func(i, j int) bool { return notes[i].Written.Before(notes[j].Written) })
	return notes, bad, nil
}

// noteStorageError is an error of the storage while reading a note.
type noteStorageError struct{ err error }

func (e noteStorageError) Error() string { return e.err.Error() }
func (e noteStorageError) Unwrap() error { return e.err }

func (r *Repository) loadRecoverNote(ctx context.Context, name string) (*RecoverNote, error) {
	sealed, err := backend.LoadMax(ctx, r.be, name, maxRecoverNoteSize)
	if err != nil {
		return nil, noteStorageError{err}
	}
	if base := name[strings.LastIndex(name, "/")+1:]; base != Hash(sealed).String() {
		return nil, errors.New("content hash mismatch")
	}
	b, err := r.open(sealed)
	if err != nil {
		return nil, err
	}
	var n RecoverNote
	if err := json.Unmarshal(b, &n); err != nil {
		return nil, err
	}
	if n.Written.IsZero() || n.Started.IsZero() {
		return nil, errors.New("not a recover note")
	}
	n.Name = name
	return &n, nil
}

// RemoveRecoverNotes removes the notes of a run (the offer to recover its
// data was dismissed): prune no longer keeps what they name. It returns how
// many were removed.
func (r *Repository) RemoveRecoverNotes(ctx context.Context, run int64) (int, error) {
	notes, _, err := r.RecoverNotes(ctx)
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, n := range notes {
		if n.Run != run {
			continue
		}
		if err := r.be.Remove(ctx, n.Name); err != nil && !errors.Is(err, backend.ErrNotFound) {
			return removed, err
		}
		removed++
	}
	return removed, nil
}

// RecoverNoter writes the notes of one running backup.
type RecoverNoter struct {
	r     *Repository
	every time.Duration
	warn  func(error)

	mu       sync.Mutex
	base     RecoverNote
	folders  map[string]NotedFolder // by path key
	children map[string][]string    // parent key → keys of noted children
	dirty    bool
	seq      int
	written  []string // the notes on the storage, oldest first
	noted    int      // folders in the newest note on the storage

	stop chan struct{}
	done chan struct{}
}

// NewRecoverNoter starts writing notes of the backup base describes every
// interval (when something changed). warn, if set, gets write errors (the
// backup goes on: the notes only help a recovery).
func NewRecoverNoter(r *Repository, base RecoverNote, every time.Duration, warn func(error)) *RecoverNoter {
	if base.Started.IsZero() {
		base.Started = time.Now().UTC()
	}
	n := &RecoverNoter{r: r, every: every, warn: warn, base: base,
		folders: map[string]NotedFolder{}, children: map[string][]string{},
		stop: make(chan struct{}), done: make(chan struct{})}
	go n.loop()
	return n
}

func pathKey(comps []string) string { return strings.Join(comps, "\x00") }

// FolderDone records a finished folder; the folders below it leave the
// list (it names them).
func (n *RecoverNoter) FolderDone(comps []string, tree ID) {
	if len(comps) == 0 {
		return
	}
	k := pathKey(comps)
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, c := range n.children[k] {
		delete(n.folders, c)
	}
	delete(n.children, k)
	if _, ok := n.folders[k]; !ok && len(n.folders) >= MaxNotedFolders {
		return
	}
	n.folders[k] = NotedFolder{Comps: slices.Clone(comps), Tree: tree}
	pk := pathKey(comps[:len(comps)-1])
	n.children[pk] = append(n.children[pk], k)
	n.dirty = true
}

func (n *RecoverNoter) loop() {
	defer close(n.done)
	t := time.NewTicker(n.every)
	defer t.Stop()
	for {
		select {
		case <-n.stop:
			return
		case <-t.C:
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			n.write(ctx)
			cancel()
		}
	}
}

// write stores a note when the list changed and removes the older ones.
func (n *RecoverNoter) write(ctx context.Context) {
	n.mu.Lock()
	if !n.dirty {
		n.mu.Unlock()
		return
	}
	note := n.base
	note.Folders = make([]NotedFolder, 0, len(n.folders))
	for _, f := range n.folders {
		note.Folders = append(note.Folders, f)
	}
	n.seq++
	note.Seq = n.seq
	n.dirty = false
	n.mu.Unlock()
	sort.Slice(note.Folders, func(i, j int) bool {
		return pathKey(note.Folders[i].Comps) < pathKey(note.Folders[j].Comps)
	})
	name, err := n.r.saveRecoverNote(ctx, &note)
	if err != nil {
		n.mu.Lock()
		n.dirty = true
		n.mu.Unlock()
		if n.warn != nil {
			n.warn(fmt.Errorf("write the recover note: %w", err))
		}
		return
	}
	n.mu.Lock()
	old := n.written
	n.written = []string{name}
	n.noted = len(note.Folders)
	n.mu.Unlock()
	for _, o := range old {
		if o == name {
			continue
		}
		if err := n.r.be.Remove(ctx, o); err != nil && !errors.Is(err, backend.ErrNotFound) {
			n.mu.Lock()
			n.written = append([]string{o}, n.written...)
			n.mu.Unlock()
		}
	}
}

// Finish stops the notes. After a saved snapshot (saved) they are removed:
// the snapshot holds the data. Otherwise the newest list is written once
// more (a cancelled or failed backup), and Finish returns how many folders
// the note on the storage names (0: nothing to recover by name).
func (n *RecoverNoter) Finish(ctx context.Context, saved bool) int {
	close(n.stop)
	<-n.done
	if !saved {
		n.write(ctx)
		n.mu.Lock()
		defer n.mu.Unlock()
		return n.noted
	}
	n.mu.Lock()
	names := n.written
	n.written = nil
	n.mu.Unlock()
	for _, name := range names {
		if err := n.r.be.Remove(ctx, name); err != nil && !errors.Is(err, backend.ErrNotFound) && n.warn != nil {
			n.warn(fmt.Errorf("remove the recover note: %w", err))
		}
	}
	return 0
}

// recoverHold is what prune keeps for the notes of interrupted backups:
// the folders they name and everything below them that is stored (also in
// packs no index names yet: prune verifies and indexes those it keeps).
// used are the blobs the snapshots use (not walked again); say logs the
// packs it skips. It returns the held blobs, the expired notes (to
// remove), how many notes are live and when the first of them expires.
func (r *Repository) recoverHold(ctx context.Context, used map[BlobHandle]bool, now time.Time, say func(string, ...any)) (held map[BlobHandle]bool, expired []string, live int, until time.Time, err error) {
	notes, _, err := r.RecoverNotes(ctx)
	if err != nil {
		return nil, nil, 0, time.Time{}, fmt.Errorf("read the recover notes: %w", err)
	}
	held = map[BlobHandle]bool{}
	var roots []ID
	for _, n := range notes {
		if n.expired(now) {
			expired = append(expired, n.Name)
			continue
		}
		live++
		if end := n.Written.Add(RecoverGrace); until.IsZero() || end.Before(until) {
			until = end
		}
		for _, f := range n.Folders {
			roots = append(roots, f.Tree)
		}
	}
	if len(roots) == 0 {
		return held, expired, live, until, nil
	}
	// Folder listings in packs no index names (the last packs of the
	// interrupted run): read from the pack headers.
	type at struct {
		pack ID
		blob PackedBlob
	}
	// Only what is missing or damaged is skipped: any other error of the
	// storage fails prune (and the retention that runs it), so that data a
	// note still needs is never freed because it could not be read just
	// then (fail closed, 0.75 review S4).
	fail := func(err error) (map[BlobHandle]bool, []string, int, time.Time, error) {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return nil, nil, 0, time.Time{}, fmt.Errorf("read what the recover notes name: %w", err)
	}
	side := map[ID]at{}
	packs, err := r.ListPacks(ctx)
	if err != nil && !errors.Is(err, backend.ErrNotFound) {
		return fail(err)
	}
	indexed := r.idx.Packs()
	for _, p := range packs {
		if _, ok := indexed[p]; ok {
			continue
		}
		hdr, err := r.ReadPackHeader(ctx, p)
		if err != nil {
			if errors.Is(err, errPackHeader) || errors.Is(err, backend.ErrNotFound) {
				continue // damaged, or removed since the listing
			}
			if ctx.Err() == nil {
				// A pack too short to hold a header is damaged, not a
				// storage problem: reading it again does not help, and
				// stopping prune for it would stop it for good (as the
				// index rebuild treats it).
				size, serr := r.be.Size(ctx, packName(p))
				switch {
				case errors.Is(serr, backend.ErrNotFound):
					continue
				case serr == nil && size < packTrailerLen:
					say("pack %s: only %d bytes, too short to hold a header: skipped", p.Short(), size)
					continue
				}
			}
			return fail(err)
		}
		for _, b := range hdr {
			if b.Type == TreeBlob {
				side[b.ID] = at{p, b}
			}
		}
	}
	// load reads a folder listing; nil without an error: not stored, gone
	// or damaged (nothing to keep of it).
	load := func(id ID) (*Tree, error) {
		var pack ID
		var blob PackedBlob
		loc, indexed := r.idx.Lookup(BlobHandle{Type: TreeBlob, ID: id})
		if indexed {
			pack, blob = loc.Pack, PackedBlob{Offset: loc.Offset, Length: loc.Length, Raw: loc.Raw}
		} else if s, ok := side[id]; ok {
			pack, blob = s.pack, s.blob
		} else {
			return nil, nil // never stored
		}
		if blob.Length > maxStoredBlob {
			return nil, nil // invalid stored size: damaged
		}
		stored, err := r.be.LoadRange(ctx, packName(pack), int64(blob.Offset), int(blob.Length))
		if errors.Is(err, backend.ErrNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		b, err := r.decodeBlob(id, TreeBlob, stored, blob.Raw)
		if err != nil && indexed {
			// The index says the listing is stored there and the storage
			// handed the bytes over, but they do not decode: corruption,
			// not a run cut short. What it lists cannot be told, so prune
			// stops rather than free it (a data check finds the pack, and
			// Repair takes it out of the index; dismissing the recovery
			// removes the note).
			return nil, fmt.Errorf("the folder listing %s in pack %s that a recover note names is damaged (%v): run a data check and repair the repository, or dismiss the recovery of the interrupted backup", id.Short(), pack.Short(), err)
		}
		if err != nil {
			// A listing only the header of an unindexed pack names: the
			// last uploads of the interrupted run, which may be cut or
			// damaged like the packs prune itself sets aside (nothing to
			// keep of it).
			return nil, nil
		}
		var t Tree
		if err := json.Unmarshal(b, &t); err != nil {
			return nil, nil // damaged
		}
		return &t, nil
	}
	queue := roots
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, nil, 0, time.Time{}, err
		}
		id := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		h := BlobHandle{Type: TreeBlob, ID: id}
		if held[h] || used[h] {
			continue // a snapshot uses it (and all below it) already
		}
		t, err := load(id)
		if err != nil {
			return fail(err)
		}
		if t == nil {
			continue // never stored or damaged: nothing to keep of it
		}
		held[h] = true
		for _, n := range t.Nodes {
			for _, c := range n.Content {
				held[BlobHandle{Type: DataBlob, ID: c}] = true
			}
			if n.Subtree != nil {
				queue = append(queue, *n.Subtree)
			}
		}
	}
	return held, expired, live, until, nil
}
