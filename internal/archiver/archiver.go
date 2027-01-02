// Package archiver creates snapshots of files and folders.
package archiver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/max-zit/backupzit/internal/anomaly"
	"github.com/max-zit/backupzit/internal/fsutil"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/restic/chunker"
)

// Options configure a backup run.
type Options struct {
	Paths []string
	Tags  []string
	// Parent is used to skip reading files whose size and mtime are
	// unchanged. If nil, the latest snapshot with the same host and paths
	// is used (unless NoParent is set).
	Parent   *repo.Snapshot
	NoParent bool
	// SkipParent, if set, rules snapshots out as the parent found here:
	// backups the console recorded as imported from another console (G3).
	SkipParent func(*repo.Snapshot) bool
	Hostname   string
	Version    string
	// Excludes are glob patterns matched against the base name (*.tmp,
	// node_modules); a pattern with a path separator is matched against the
	// full path (/srv/data/cache, C:\Data\Temp\*).
	Excludes []string
	// SkipFile, if set, leaves out the files it returns true for, by their
	// path as the walk sees it: the agent's own configuration also under
	// another name of its folder (0.80 S7). A source named so is an error.
	SkipFile func(path string) bool
	// Progress, if set, is called for each file processed, and about every
	// 500 ms while one file is read. Files and Bytes count the files done;
	// BytesRead and Bytes include what was read of the file in progress.
	Progress func(path string, s *repo.SnapshotStats)
	// Warn, if set, gets problems that do not stop the backup and are not
	// about one file (the previous backup could not be read).
	Warn func(msg string)
	// VSS reads the sources from Volume Shadow Copy snapshots (Windows)
	// or from an APFS local snapshot of the data volume (macOS). If a
	// snapshot cannot be created the volume is read live and a warning is
	// recorded.
	VSS bool
	// VSSRequired fails the backup, before any file is read, when a source
	// is on a volume that could not be snapshotted (a job set to "VSS
	// required", #90) instead of reading it live with a warning.
	VSSRequired bool
	// VSSTimeout bounds snapshot creation (default 5 minutes).
	VSSTimeout time.Duration
	// ExtraMounts are mount points of other file systems that are backed up
	// although OneFileSystem is set (e.g. /boot/efi below /).
	ExtraMounts []string
	// System is stored with the snapshot of a Linux system backup.
	System *repo.SystemLayout
	// SQL is stored with the snapshot of a SQL Server backup.
	SQL *repo.SQLBackup
	// CompleteOnly saves the snapshot only when every file was read; else
	// Run returns it unsaved (zero ID) with its stats, and its data goes
	// with the next prune. A SQL backup missing a dump or a log is no
	// restore point, but a saved snapshot of it kept the job's tag: the
	// job's retention counted it as one of the backups to keep, and MySQL
	// log backups went on after the logs it lacked (L-N22).
	CompleteOnly bool
	// OneFileSystem does not descend into directories on other file systems
	// (mount points); they are stored empty.
	OneFileSystem bool
	// FileReaders is how many files are read at once (0: FileReaders()).
	FileReaders int
	// FolderDone, if set, is called with each folder (its source path) once
	// its tree is saved: the recover notes of the run (#151).
	FolderDone func(path string, tree repo.ID)
	// SourceUnreadable, if set, is called from the walk when a path of
	// Paths itself could not be read: not found when the walk came to it,
	// its folder not listed, or the file not read. Errors of files and
	// folders below a source are not reported here (they are in the stats).
	SourceUnreadable func(path string, err error)
	// CheckSource, if set, decides on each of Paths right before it is read
	// (from read: the path itself or its place in a snapshot); with an error
	// the source is left out like one that cannot be read.
	CheckSource func(path, read string) error
	// ChangedWhileRead, if set, is called when the size of a file changed
	// while it was read (no snapshot of its volume): the stored content is
	// what was read. Calls do not overlap.
	ChangedWhileRead func(path string)
	// Vanished, if set, is called for each file that was deleted or renamed
	// before it could be read (counted in FilesVanished).
	Vanished func(path string)
	// Counted, if set, is called once with the number of files in the sources
	// and their size, counted beside the backup; not when the backup ends first.
	Counted func(files, bytes uint64)
}

// Archiver performs one backup run.
type Archiver struct {
	r     *repo.Repository
	bw    *repo.BlobWriter // the chunks and trees of the run
	moved *repo.MovedFiles // nil: not asked for
	opts  Options
	stats repo.SnapshotStats
	// snaps are the snapshots the sources are read from (nil: none).
	snaps snapshotSet
	// parentDev is the file system of the directory being archived
	// (OneFileSystem).
	parentDev *uint64
	// pseudo are mount points of kernel file systems (Linux): kept as empty
	// folders, never read.
	pseudo map[string]bool
	// gone are the entries of the folder being archived that were not there
	// any more when they were to be read (used by the walk only).
	gone *goneFiles
	// skips are system folders kept empty (macOS: caches, swap, other
	// volumes; systemSkips), except roots, the paths the job names.
	skips *skipSet
	roots []string
	// sources are the paths of the sources as the walk sees them, for
	// Options.SourceUnreadable.
	sources     map[string]bool
	xattrWarned bool // archivePath (the walk only)
	// links maps hard link keys to the first stored node (used by the walk
	// only: hard-linked files are read in the walk, not by the readers).
	links map[string]*repo.Node

	// Files are read by several readers at once (0.67, #88): the walk of
	// the folders stays in order (trees, counts, excludes, hard links), and
	// the content of each file that has to be read goes to one of the
	// readers, each with its own chunker and buffer. A folder waits for its
	// files before it saves its tree, so the snapshot is the same as one made
	// file by file. mu guards stats, inflight and lastProgress, which the
	// readers update too.
	mu      sync.Mutex
	readers chan *fileReader
	// inflight are the files being read, with the bytes read of each, and
	// lastProgress the time of the last Progress call: the progress moves
	// inside large files too (#88).
	inflight     map[*curFile]struct{}
	lastProgress time.Time
}

// curFile is a file being read, with the bytes read of it.
type curFile struct {
	size, read uint64
	walked     fs.FileInfo // what the walk saw: the reader opens the same file
}

// fileReader reads and cuts the content of one file at a time.
type fileReader struct {
	buf []byte
	chk *chunker.Chunker
}

// FileReaders is how many files a backup reads at once by default: half of
// the CPUs Go may use, at least 1 and at most 8, so that a backup leaves
// room for the machine it runs on (a variable for tests).
var FileReaders = func() int { return max(1, min(runtime.GOMAXPROCS(0)/2, 8)) }

// startReaders makes the readers of a run (n <= 0: FileReaders()).
func (a *Archiver) startReaders(n int) {
	if n <= 0 {
		n = FileReaders()
	}
	a.readers = make(chan *fileReader, n)
	for range n {
		a.readers <- &fileReader{buf: make([]byte, chunker.MaxSize), chk: chunker.New(nil, a.r.ChunkerPolynomial())}
	}
	a.inflight = map[*curFile]struct{}{}
}

// progressEvery is how often Progress is called while one file is read
// (a variable so that tests can shorten it).
var progressEvery = 500 * time.Millisecond

// progress calls opts.Progress with the stats so far. The file being read
// counts with the bytes read of it, not as a whole file yet: one 50 GB file
// would otherwise count as done when it starts and then show nothing until
// it ends (#88). The numbers never go down.
func (a *Archiver) progress(p string) {
	if a.opts.Progress == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.progressLocked(p)
}

// progressLocked is progress with a.mu held. The files being read count
// with the bytes read of them, not as whole files yet.
func (a *Archiver) progressLocked(p string) {
	if a.opts.Progress == nil {
		return
	}
	a.lastProgress = time.Now()
	st := a.stats
	// The error list only grows, so the callback gets it as it is, with its
	// capacity cut off so that an append of its own cannot write into ours.
	// A copy per file made a backup with many unreadable files quadratic.
	// The cloud-only list is edited in place, but holds 50 folders at most.
	st.Errors = slices.Clip(a.stats.Errors)
	st.CloudOnly = slices.Clone(a.stats.CloudOnly)
	for c := range a.inflight {
		st.Files--
		st.Bytes = st.Bytes - c.size + min(c.read, c.size)
	}
	a.opts.Progress(p, &st)
}

// snapshotSet is a point-in-time view of the sources' volumes: VSS
// snapshots on Windows (vss.Set), an APFS local snapshot on macOS
// (apfssnap.Set).
type snapshotSet interface {
	// Map translates an original path into where its data is read from.
	Map(p string) string
	// Volumes lists the volumes read from a snapshot.
	Volumes() []string
	// Close deletes the snapshots; it may be called more than once.
	Close() error
}

// src maps an original path to where its data is read from (the snapshot
// when one exists for its volume). The stored path stays the original.
func (a *Archiver) src(p string) string {
	if a.snaps == nil {
		return p
	}
	return a.snaps.Map(p)
}

// closeSnapshots releases the snapshots and records a failure as a warning:
// the backup itself is complete.
func (a *Archiver) closeSnapshots() {
	if a.snaps == nil {
		return
	}
	if err := a.snaps.Close(); err != nil {
		a.addError(snapshotItem, fmt.Errorf("delete snapshot: %w", err))
	}
}

// makeSnapshots creates the snapshots of a run (replaced in tests).
var makeSnapshots = createSnapshots

// requireSnapshots returns an error when one of the sources is not read
// from a snapshot (a job set to "VSS required", #90): its volume could not
// be snapshotted, or it is a network path. problems are what snapshot
// creation reported.
func requireSnapshots(snaps snapshotSet, sources []string, problems []string) error {
	var live []string
	for _, p := range sources {
		if snaps == nil || snaps.Map(p) == p {
			live = append(live, p)
		}
	}
	if len(live) == 0 {
		return nil
	}
	msg := "the job requires VSS, but no VSS snapshot could be made of " + strings.Join(live, ", ") + ", so nothing was backed up"
	if len(problems) > 0 {
		msg += ". What VSS reported: " + strings.Join(problems, "; ")
	}
	return errors.New(msg)
}

// snapshotVolumes lists the volumes read from a snapshot.
func (a *Archiver) snapshotVolumes() []string {
	if a.snaps == nil {
		return nil
	}
	return a.snaps.Volumes()
}

// storeEmpty tells whether the directory p on device dev is kept as an empty
// folder: a mount point of another file system with OneFileSystem, a
// kernel file system, or a system folder of systemSkips below a source. A
// path listed in ExtraMounts was asked for explicitly and is always read
// (a system backup lists /boot even when it is also seen as an automount
// point).
func (a *Archiver) storeEmpty(p string, dev uint64) bool {
	if slices.Contains(a.opts.ExtraMounts, p) {
		return false
	}
	return a.opts.OneFileSystem && a.parentDev != nil && dev != *a.parentDev || a.pseudo[p] ||
		a.skips.match(p) && !slices.Contains(a.roots, p)
}

// Run backs up opts.Paths and saves a snapshot.
func Run(ctx context.Context, r *repo.Repository, opts Options) (*repo.Snapshot, error) {
	if len(opts.Paths) == 0 {
		return nil, errors.New("no paths to back up")
	}
	if opts.Hostname == "" {
		opts.Hostname, _ = os.Hostname()
	}
	abs := make([]string, 0, len(opts.Paths))
	for _, p := range opts.Paths {
		a, err := filepath.Abs(p)
		if err != nil {
			return nil, err
		}
		if _, err := os.Lstat(a); err != nil {
			return nil, fmt.Errorf("source %s: %w", p, err)
		}
		abs = append(abs, a)
	}
	sort.Strings(abs)
	opts.Paths = abs

	if opts.Parent == nil && !opts.NoParent {
		p, err := findParent(ctx, r, opts.Hostname, abs, opts.Tags, opts.SkipParent)
		if err != nil {
			if ctx.Err() != nil {
				return nil, err
			}
			// One unreadable snapshot file must not stop every file backup
			// (A11): without a parent all files are read again, the data is
			// still deduplicated. Prune, check and repair stay strict.
			if opts.Warn != nil {
				opts.Warn("The previous backups could not be listed (" + err.Error() + "); all files were read again")
			}
			p = nil
		}
		opts.Parent = p
	}

	a := &Archiver{
		r:      r,
		opts:   opts,
		pseudo: pseudoMounts(),
		skips:  systemSkips(abs),
		roots:  abs,
	}
	if opts.System != nil {
		for _, p := range opts.System.Problems {
			a.addError("machine", errors.New(p))
		}
	}
	// Chunks and trees are compressed and encrypted on several goroutines
	// and reach the packs in the order they were saved.
	bw, err := repo.NewBlobWriter(ctx, r, writeWorkers(opts.FileReaders))
	if err != nil {
		return nil, err
	}
	bw.Fresh = &repo.FreshBlobs{}
	a.moved = &repo.MovedFiles{}
	if opts.Counted != nil {
		cctx, stop := context.WithCancel(ctx)
		counted := make(chan struct{})
		copts, pseudo, skips := opts, a.pseudo, a.skips
		go func() {
			defer close(counted)
			if files, bytes, ok := countSource(cctx, copts, pseudo, skips); ok {
				copts.Counted(files, bytes)
			}
		}()
		defer func() { stop(); <-counted }()
	}
	defer func() { _ = bw.Close() }()
	a.bw = bw
	a.startReaders(opts.FileReaders)
	start := time.Now()
	before := r.Stats()

	if opts.VSS {
		timeout := opts.VSSTimeout
		if timeout <= 0 {
			timeout = 5 * time.Minute
		}
		// Snapshot problems are warnings of the run, unless the job
		// requires snapshots and a source was left without one.
		var snapErrs []string
		a.snaps = makeSnapshots(ctx, abs, timeout, func(item string, err error) {
			snapErrs = append(snapErrs, fmt.Sprintf("%s: %v", item, err))
		})
		// Also on errors and cancels; a second Close does nothing. (A VSS
		// snapshot that cannot be deleted is released by Windows
		// eventually; an APFS one stays in the leftover ledger.)
		defer a.closeSnapshots()
		if opts.VSSRequired {
			if err := requireSnapshots(a.snaps, abs, snapErrs); err != nil {
				return nil, err
			}
		}
		a.stats.Errors = append(a.stats.Errors, snapErrs...)
	}

	var treeID repo.ID
	if runtime.GOOS != "windows" && len(abs) > 0 && abs[0] == "/" {
		// The Unix root is the snapshot's root tree; other paths are inside it
		// (with OneFileSystem, list nested file systems in ExtraMounts).
		var pnode *repo.Node
		if opts.Parent != nil {
			pt := opts.Parent.Tree
			pnode = &repo.Node{Type: repo.NodeDir, Subtree: &pt}
		}
		a.sources = map[string]bool{}
		for _, p := range abs {
			a.sources[p] = true
		}
		n, ok, err := a.archivePath(ctx, "/", "", pnode, nil)
		if err != nil {
			return nil, err
		}
		if !ok || n.Subtree == nil {
			return nil, errors.New("cannot read /")
		}
		treeID = *n.Subtree
		opts.Paths = []string{"/"}
	} else {
		root := buildVTree(abs)
		var parentTree *repo.Tree
		if opts.Parent != nil {
			// A parent tree that is gone (a damaged pack that repair took out
			// of the index) or unreadable: back up without a parent, reading
			// every file, instead of failing every later backup. Subtrees and
			// file contents of the parent are checked the same way below.
			if t, err := r.LoadTree(ctx, opts.Parent.Tree); err == nil {
				parentTree = t
			} else {
				opts.Parent = nil
			}
		}
		id, err := a.saveVDir(ctx, root, parentTree)
		if err != nil {
			return nil, err
		}
		treeID = id
	}
	// The last file counts too: progress is reported when a file starts and
	// while it is read, so without this the run would end below its total.
	a.progress("")
	if err := bw.Close(); err != nil {
		return nil, err
	}
	if err := r.Flush(ctx); err != nil {
		return nil, err
	}

	// Release snapshots before recording stats so cleanup errors are reported.
	a.closeSnapshots()

	if opts.Parent != nil && anomaly.ManyFiles(a.stats) {
		// Unreadable: none counts as moved, the check looks at all of them.
		if n, err := a.moved.In(ctx, r, opts.Parent.Tree); err == nil {
			a.stats.FilesMoved = n
		}
	}

	after := r.Stats()
	a.stats.BytesAdded = after.RawBytes - before.RawBytes
	a.stats.BytesStored = after.StoredBytes - before.StoredBytes
	a.stats.Duration = time.Since(start)

	sn := &repo.Snapshot{
		Time:           start.UTC(),
		Hostname:       opts.Hostname,
		Paths:          opts.Paths,
		Tags:           opts.Tags,
		Tree:           treeID,
		Stats:          a.stats,
		ProgramVersion: opts.Version,
		VSSVolumes:     a.snapshotVolumes(),
		System:         opts.System,
		SQL:            opts.SQL,
	}
	if u, err := user.Current(); err == nil {
		sn.Username = u.Username
	}
	if opts.Parent != nil {
		pid := opts.Parent.ID
		sn.Parent = &pid
	}
	if opts.CompleteOnly && len(sn.Stats.Errors) > 0 {
		return sn, nil
	}
	if _, err := r.SaveSnapshot(ctx, sn); err != nil {
		return nil, fmt.Errorf("save snapshot: %w", err)
	}
	return sn, nil
}

// Dir stores the directory dir and everything below it as one node named
// name, without saving a snapshot: the caller places the node in its own
// tree. Unchanged files are taken from parent, the node of the same
// directory in an earlier backup (nil: read everything). Only opts.Excludes,
// opts.OneFileSystem and opts.Progress are used. Files that cannot be read
// are listed in the returned stats' errors.
func Dir(ctx context.Context, r *repo.Repository, dir, name string, parent *repo.Node, opts Options) (repo.Node, repo.SnapshotStats, error) {
	a := &Archiver{
		r:      r,
		opts:   opts,
		pseudo: pseudoMounts(),
		skips:  systemSkips([]string{dir}),
		roots:  []string{dir},
	}
	bw, err := repo.NewBlobWriter(ctx, r, writeWorkers(opts.FileReaders))
	if err != nil {
		return repo.Node{}, a.stats, err
	}
	defer func() { _ = bw.Close() }()
	a.bw = bw
	a.startReaders(opts.FileReaders)
	n, ok, err := a.archivePath(ctx, dir, name, parent, nil)
	if err != nil {
		return n, a.stats, err
	}
	a.progress(dir) // the last file counts too (see Run)
	// The caller flushes the repository: every blob must be in a pack by then.
	if err := bw.Close(); err != nil {
		return n, a.stats, err
	}
	if !ok || n.Type != repo.NodeDir || n.Subtree == nil {
		if len(a.stats.Errors) > 0 {
			return n, a.stats, errors.New(a.stats.Errors[0])
		}
		return n, a.stats, fmt.Errorf("%s is not a directory", dir)
	}
	return n, a.stats, nil
}

// The parent is the newest snapshot of the same job (tag job:N), first one with
// the same paths, which change when a {users} or wildcard source finds other
// folders; else the newest of the host with the same paths. Unchanged files are
// found by their path in either. Another job's comes last (0.89): compared with
// that, files the other job has already stored encrypted looked unchanged, and
// the check for suspicious backups said nothing. A snapshot skip rules out is
// never the parent.
func findParent(ctx context.Context, r *repo.Repository, host string, paths, tags []string, skip func(*repo.Snapshot) bool) (*repo.Snapshot, error) {
	all, err := r.ListSnapshots(ctx)
	if err != nil {
		return nil, err
	}
	sns := all
	if skip != nil {
		sns = nil
		for _, sn := range all {
			if !skip(sn) {
				sns = append(sns, sn)
			}
		}
	}
	newest := func(ok func(*repo.Snapshot) bool) *repo.Snapshot {
		for i := len(sns) - 1; i >= 0; i-- {
			if sns[i].Hostname == host && ok(sns[i]) {
				return sns[i]
			}
		}
		return nil
	}
	for _, t := range tags {
		if !strings.HasPrefix(t, "job:") || t == "job:0" {
			continue
		}
		own := func(sn *repo.Snapshot) bool { return slices.Contains(sn.Tags, t) }
		if sn := newest(func(sn *repo.Snapshot) bool { return own(sn) && equalStrings(sn.Paths, paths) }); sn != nil {
			return sn, nil
		}
		if sn := newest(own); sn != nil {
			return sn, nil
		}
	}
	return newest(func(sn *repo.Snapshot) bool { return equalStrings(sn.Paths, paths) }), nil
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// vdir is an intermediate directory on the way from the root to a source.
type vdir struct {
	realPath string // OS path of this directory ("" for the virtual root)
	source   bool   // this entry is a backup source; archive it entirely
	children map[string]*vdir
}

func buildVTree(paths []string) *vdir {
	root := &vdir{children: map[string]*vdir{}}
	for _, p := range paths {
		comps, err := fsutil.SnapshotComponents(p)
		if err != nil || len(comps) == 0 {
			continue
		}
		cur := root
		for i, c := range comps {
			if cur.source {
				break // an ancestor is already a full source
			}
			child, ok := cur.children[c]
			if !ok {
				child = &vdir{realPath: fsutil.OriginalPath(comps[:i+1]), children: map[string]*vdir{}}
				cur.children[c] = child
			}
			cur = child
		}
		cur.source = true
		cur.children = nil
	}
	return root
}

func (a *Archiver) saveVDir(ctx context.Context, d *vdir, parent *repo.Tree) (repo.ID, error) {
	names := make([]string, 0, len(d.children))
	for n := range d.children {
		names = append(names, n)
	}
	sort.Strings(names)
	t := &repo.Tree{}
	for _, name := range names {
		child := d.children[name]
		var pnode *repo.Node
		if parent != nil {
			pnode = parent.Find(name)
		}
		if child.source {
			a.markSource(child.realPath)
			if a.opts.SkipFile != nil && a.opts.SkipFile(child.realPath) {
				a.addError(child.realPath, errors.New("the agent's own configuration (with its secret) is never backed up; remove it from the job"))
				continue
			}
			if a.opts.CheckSource != nil {
				if err := a.opts.CheckSource(child.realPath, a.src(child.realPath)); err != nil {
					a.addError(child.realPath, err)
					a.sourceFailed(child.realPath, err)
					continue
				}
			}
			n, ok, err := a.archivePath(ctx, child.realPath, name, pnode, nil)
			if err != nil {
				return repo.ID{}, err
			}
			if ok {
				t.Nodes = append(t.Nodes, n)
			}
			continue
		}
		var ptree *repo.Tree
		if pnode != nil && pnode.Type == repo.NodeDir && pnode.Subtree != nil {
			ptree, _ = a.r.LoadTree(ctx, *pnode.Subtree)
		}
		sub, err := a.saveVDir(ctx, child, ptree)
		if err != nil {
			return repo.ID{}, err
		}
		n := repo.Node{Name: name, Type: repo.NodeDir, Mode: uint32(fs.ModeDir | 0o755), Subtree: &sub}
		if fi, err := os.Stat(a.src(child.realPath)); err == nil {
			n.Mode = uint32(fi.Mode())
			n.ModTime = fi.ModTime().UTC()
			n.WinAttrs = fsutil.WinAttrs(fi)
		}
		t.Nodes = append(t.Nodes, n)
	}
	t.Sort()
	return a.bw.SaveTree(ctx, t)
}

// markSource records p as the path of a source (Options.SourceUnreadable).
func (a *Archiver) markSource(p string) {
	if a.sources == nil {
		a.sources = map[string]bool{}
	}
	a.sources[p] = true
}

// sourceFailed reports p to Options.SourceUnreadable when it is a source.
// It runs in the walk (a file source is read in the walk too).
func (a *Archiver) sourceFailed(p string, err error) {
	if a.opts.SourceUnreadable != nil && a.sources[p] {
		a.opts.SourceUnreadable(p, err)
	}
}

func (a *Archiver) addError(path string, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.stats.Errors = append(a.stats.Errors, fmt.Sprintf("%s: %v", path, err))
}

func (a *Archiver) excluded(p, name string) bool { return Excluded(a.opts.Excludes, p, name) }

// Excluded tells whether one of the patterns leaves out the file or folder p
// with the given name.
func Excluded(patterns []string, p, name string) bool {
	for _, pat := range patterns {
		if strings.ContainsAny(pat, `/\`) {
			if matchPath(pat, p) {
				return true
			}
		} else if ok, _ := filepath.Match(pat, name); ok {
			return true
		}
	}
	return false
}

// matchPath matches a full-path exclusion: the pattern in either slash
// style, without a trailing separator, and case-insensitive on Windows.
func matchPath(pat, p string) bool {
	norm := func(s string) string {
		s = filepath.Clean(filepath.FromSlash(s))
		if runtime.GOOS == "windows" {
			s = strings.ToLower(s)
		}
		return s
	}
	ok, _ := filepath.Match(norm(pat), norm(p))
	return ok
}

// archivePath stores the file, directory or symlink at p. ok is false if
// the entry was skipped (error recorded or unsupported type).
func (a *Archiver) archivePath(ctx context.Context, p, name string, parent *repo.Node, pend *[]*pendingFile) (repo.Node, bool, error) {
	if err := ctx.Err(); err != nil {
		return repo.Node{}, false, err
	}
	fi, err := os.Lstat(a.src(p))
	if err != nil {
		if a.noteGone(p, err) {
			return repo.Node{}, false, nil
		}
		a.addError(p, err)
		a.sourceFailed(p, err)
		return repo.Node{}, false, nil
	}
	n := repo.Node{
		Name:     name,
		Mode:     uint32(fi.Mode()),
		ModTime:  fi.ModTime().UTC(),
		WinAttrs: fsutil.WinAttrs(fi),
	}
	if runtime.GOOS != "windows" {
		var xerr error
		if n.Unix, xerr = unixMeta(a.src(p), fi); xerr != nil && !a.xattrWarned {
			// Once per run: a failing disk has this on many files.
			a.xattrWarned = true
			a.addError(p, fmt.Errorf("access rights (ACLs) or other extended attributes could not be read, here and maybe on more files; their contents are backed up: %w", xerr))
		}
	}
	switch {
	case fi.Mode().IsRegular():
		n.Type = repo.NodeFile
		cur, need, err := a.prepareFile(p, fi, &n, parent)
		linked := n.Unix != nil && n.Unix.LinkKey != ""
		if err == nil && need {
			rd := <-a.readers // waits for a free reader
			if pend != nil && !linked && cap(a.readers) > 1 {
				// Read by a reader while the walk goes on; the folder fills
				// in the content before it saves its tree.
				pf := &pendingFile{path: p, done: make(chan struct{})}
				nn := n
				go func() {
					pf.err = a.readFile(ctx, rd, cur, p, &nn, parent)
					pf.node = nn
					a.readers <- rd
					close(pf.done)
				}()
				*pend = append(*pend, pf)
				return n, true, nil
			}
			err = a.readFile(ctx, rd, cur, p, &n, parent)
			a.readers <- rd
		}
		if err == nil {
			a.rememberLink(&n)
		}
		if err != nil {
			return a.fileFailed(ctx, p, n, err)
		}
		return n, true, nil

	case fi.IsDir():
		n.Type = repo.NodeDir
		a.mu.Lock()
		a.stats.Dirs++
		a.mu.Unlock()
		dev, _ := deviceOf(fi)
		if a.storeEmpty(p, dev) {
			// A mount point of another file system: keep the directory, not
			// its contents (system backups list each file system as a path).
			id, err := a.bw.SaveTree(ctx, &repo.Tree{})
			if err != nil {
				return n, false, err
			}
			n.Subtree = &id
			return n, true, nil
		}
		savedDev := a.parentDev
		a.parentDev = &dev
		defer func() { a.parentDev = savedDev }()
		var ptree *repo.Tree
		if parent != nil && parent.Type == repo.NodeDir && parent.Subtree != nil {
			ptree, _ = a.r.LoadTree(ctx, *parent.Subtree)
		}
		// Windows looks up which folder fi is only when it is first compared,
		// by its path: asked now, or lookAgain would compare a folder put in
		// its place with itself and take all its files for deleted ones.
		known := os.SameFile(fi, fi)
		entries, err := os.ReadDir(a.src(p))
		if err != nil {
			a.addError(p, err)
			a.sourceFailed(p, err)
			// Keep the directory itself so the structure is restorable.
		}
		maildirOrder(entries)
		t := &repo.Tree{}
		// The files of this folder that readers read; none is left running
		// when the folder is done, also not after an error.
		var pend []*pendingFile
		defer func() { waitPending(pend) }()
		gone := &goneFiles{dir: p}
		savedGone := a.gone
		a.gone = gone
		defer func() { a.gone = savedGone }()
		done := map[string]bool{} // names dealt with
		for len(entries) > 0 {
			for _, e := range entries {
				done[e.Name()] = true
				if a.excluded(filepath.Join(p, e.Name()), e.Name()) || a.opts.SkipFile != nil && a.opts.SkipFile(filepath.Join(p, e.Name())) {
					continue
				}
				var pn *repo.Node
				if ptree != nil {
					pn = ptree.Find(e.Name())
				}
				before, missed := len(pend), len(gone.files)
				child, ok, err := a.archivePath(ctx, filepath.Join(p, e.Name()), e.Name(), pn, &pend)
				if err != nil {
					return n, false, err
				}
				if e.IsDir() && len(gone.files) > missed {
					gone.files[missed].dir = true
				}
				if ok {
					if len(pend) > before {
						pend[len(pend)-1].idx = len(t.Nodes)
					}
					t.Nodes = append(t.Nodes, child)
				}
			}
			err = a.collectPending(ctx, t, pend)
			pend = nil
			if err != nil {
				return n, false, err
			}
			entries = a.lookAgain(gone, fi, known, done)
		}
		t.Sort()
		id, err := a.bw.SaveTree(ctx, t)
		if err != nil {
			return n, false, err
		}
		n.Subtree = &id
		if a.opts.FolderDone != nil {
			a.opts.FolderDone(p, id)
		}
		return n, true, nil

	case fi.Mode()&fs.ModeSymlink != 0 || fi.Mode()&fs.ModeIrregular != 0:
		target, err := os.Readlink(a.src(p))
		if err != nil {
			a.addError(p, fmt.Errorf("unsupported special file: %w", err))
			return n, false, nil
		}
		if volumeMountTarget(target) && !clusterStorage(p) && !a.volumeIsSource(target) {
			// Windows shows a volume mounted in a folder as a link to it:
			// only the link is stored, so its files must not look backed up.
			a.addError(p, errors.New("another volume is mounted in this folder: its files are not in this backup; back that volume up as a source of its own, for example by its drive letter, or exclude the folder to end this warning"))
		}
		n.Type = repo.NodeSymlink
		n.LinkTarget = target
		return n, true, nil

	case fi.Mode()&fs.ModeDevice != 0 && n.Unix != nil:
		n.Type = repo.NodeDev
		return n, true, nil

	case fi.Mode()&fs.ModeNamedPipe != 0 && n.Unix != nil:
		n.Type = repo.NodeFifo
		return n, true, nil

	default:
		// Sockets (and devices on Windows): not backed up.
		return n, false, nil
	}
}

// maildirOrder puts the folder new of a Maildir before cur: a mail server
// moves a message from new to cur when somebody opens the mailbox, and one
// moved during the backup would otherwise be in neither of them.
func maildirOrder(entries []fs.DirEntry) {
	at := map[string]int{}
	for i, e := range entries {
		if e.IsDir() && (e.Name() == "cur" || e.Name() == "new" || e.Name() == "tmp") {
			at[e.Name()] = i
		}
	}
	if len(at) == 3 && at["cur"] < at["new"] {
		entries[at["cur"]], entries[at["new"]] = entries[at["new"]], entries[at["cur"]]
	}
}

// repoError marks failures of the repository (not of the source file);
// these abort the backup instead of being recorded per file.
type repoError struct{ err error }

func (e *repoError) Error() string { return e.err.Error() }

// openSource opens a file to back up; tests replace it.
var openSource = func(p string) (io.ReadCloser, error) { return openFile(p) }

// pendingFile is a file a reader reads while the walk goes on: idx is its
// place in its folder's tree, node and err what the reader made of it.
type pendingFile struct {
	path string
	idx  int
	node repo.Node
	err  error
	done chan struct{}
}

// waitPending waits until the readers are done with the files.
func waitPending(pend []*pendingFile) {
	for _, pf := range pend {
		<-pf.done
	}
}

// collectPending puts the content the readers read into the folder's tree
// t, in the order of the walk; files that failed are left out (and recorded
// like any file that could not be read). A failure of the repository or a
// cancel stops the backup.
func (a *Archiver) collectPending(ctx context.Context, t *repo.Tree, pend []*pendingFile) error {
	var drop map[int]bool
	var stop error
	for _, pf := range pend {
		<-pf.done
		if pf.err == nil {
			t.Nodes[pf.idx] = pf.node
			continue
		}
		if _, _, err := a.fileFailed(ctx, pf.path, pf.node, pf.err); err != nil && stop == nil {
			stop = err
		}
		if drop == nil {
			drop = map[int]bool{}
		}
		drop[pf.idx] = true
	}
	if stop != nil {
		return stop
	}
	if len(drop) > 0 {
		kept := t.Nodes[:0]
		for i, n := range t.Nodes {
			if !drop[i] {
				kept = append(kept, n)
			}
		}
		t.Nodes = kept
	}
	return nil
}

// fileFailed decides what a file that could not be backed up means: a
// cloud-only file is left out (already counted), a cancel or a failure of
// the repository stops the backup, anything else is recorded as an error of
// that file, which is left out.
func (a *Archiver) fileFailed(ctx context.Context, p string, n repo.Node, err error) (repo.Node, bool, error) {
	if errors.Is(err, errCloudOnly) {
		return n, false, nil
	}
	if ctx.Err() != nil {
		return n, false, ctx.Err()
	}
	var repoErr *repoError
	if errors.As(err, &repoErr) {
		return n, false, repoErr.err
	}
	if a.noteGone(p, err) {
		return n, false, nil
	}
	a.addError(p, err)
	a.sourceFailed(p, err)
	return n, false, nil
}

// goneFiles are entries of the folder dir that its listing named and that were
// not there any more a moment later: deleted, or renamed as mail servers do when
// a message is read.
type goneFiles struct {
	dir    string
	files  []goneFile
	rounds int
}

type goneFile struct {
	path string
	err  error
	dir  bool // a folder: with everything in it
}

// noteGone keeps p for lookAgain when it has disappeared from the folder being
// archived. A source of the job is never taken for a deleted file.
func (a *Archiver) noteGone(p string, err error) bool {
	if a.gone == nil || filepath.Dir(p) != a.gone.dir || a.sources[p] || !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	a.gone.files = append(a.gone.files, goneFile{path: p, err: err})
	return true
}

// maxLooks is how often a folder is listed again for what was renamed in it.
const maxLooks = 3

// lookAgain lists the folder of g again when files disappeared from it and
// returns the entries that are new: a renamed file is backed up under its new
// name. What is still missing was deleted, which is no error and only counted;
// a folder that is gone is one: nobody can tell how much was in it.
// But when the folder itself is not the one that was listed (fi), such as after
// a disk was unmounted, or that is not known, each file is an error as any that
// cannot be read.
func (a *Archiver) lookAgain(g *goneFiles, fi fs.FileInfo, known bool, done map[string]bool) []fs.DirEntry {
	if len(g.files) == 0 {
		return nil
	}
	asErrors := func() {
		for _, f := range g.files {
			a.addError(f.path, f.err)
		}
		g.files = nil
	}
	now, err := os.Lstat(a.src(g.dir))
	if g.rounds++; err != nil || !known || !os.SameFile(fi, now) || g.rounds > maxLooks {
		asErrors()
		return nil
	}
	entries, err := os.ReadDir(a.src(g.dir))
	if err != nil {
		asErrors()
		return nil
	}
	var again []fs.DirEntry
	there := map[string]bool{}
	for _, e := range entries {
		there[e.Name()] = true
	}
	var vanished uint64
	for _, f := range g.files {
		switch name := filepath.Base(f.path); {
		case there[name]:
			delete(done, name) // written anew under the same name
		case f.dir:
			a.addError(f.path, fmt.Errorf("the folder was deleted or renamed while the backup ran: %w", f.err))
		default:
			vanished++
			if a.opts.Vanished != nil {
				a.opts.Vanished(f.path)
			}
		}
	}
	g.files = nil
	for _, e := range entries {
		if !done[e.Name()] {
			again = append(again, e)
		}
	}
	a.mu.Lock()
	a.stats.FilesVanished += vanished
	a.mu.Unlock()
	return again
}

// archiveFile stores one file in the walk itself: counted, read when needed
// and, for a hard-linked file, remembered for its further names.
func (a *Archiver) archiveFile(ctx context.Context, p string, fi fs.FileInfo, n *repo.Node, parent *repo.Node) error {
	cur, need, err := a.prepareFile(p, fi, n, parent)
	if err == nil && need {
		rd := <-a.readers
		err = a.readFile(ctx, rd, cur, p, n, parent)
		a.readers <- rd
	}
	if err == nil {
		a.rememberLink(n)
	}
	return err
}

// rememberLink keeps a hard-linked file that was stored completely, so its
// further names share its content: only a complete one, as after a failed
// read n holds the chunks read so far (MED 3).
func (a *Archiver) rememberLink(n *repo.Node) {
	if n.Unix == nil || n.Unix.LinkKey == "" {
		return
	}
	if a.links == nil {
		a.links = map[string]*repo.Node{}
	}
	cp := *n
	a.links[n.Unix.LinkKey] = &cp
}

// prepareFile counts the file and decides whether its content has to be
// read: not for a further name of a hard-linked file already stored, an
// unchanged file of the previous backup or a file whose content is only in
// the cloud. It runs in the walk, in order.
func (a *Archiver) prepareFile(p string, fi fs.FileInfo, n *repo.Node, parent *repo.Node) (*curFile, bool, error) {
	size := uint64(fi.Size()) // #nosec G115 -- file sizes and counts are not negative
	n.Size = size
	n.CTime = changeTime(fi)
	// The file is counted in one step with what it turns out to be (shared,
	// unchanged, cloud-only or to be read), so that a reader's progress
	// report in between never sees it counted twice or taken back.
	reuse := false
	// Further hard links of a file already stored share its content.
	if n.Unix != nil && n.Unix.LinkKey != "" {
		if l, ok := a.links[n.Unix.LinkKey]; ok && l.Size == size && (len(l.Content) > 0 || size == 0) {
			n.Content, reuse = l.Content, true
		}
	}
	// Unchanged: same size and modification time and, where both backups
	// recorded it (Linux, macOS: G2), the same change time, which a write
	// that sets the modification time back changes too.
	if !reuse && parent != nil && parent.Type == repo.NodeFile && parent.Size == size &&
		parent.ModTime.Equal(n.ModTime) && sameChangeTime(parent.CTime, n.CTime) && a.allBlobsKnown(parent.Content) {
		n.Content, reuse = parent.Content, true
	}
	// Content only in the cloud and not in the previous backup: never
	// opened (cloud.go).
	cloud := !reuse && inCloud(fi, n)
	walked := fi
	if !reuse && !cloud {
		// The identity of the file the walk saw, for the reader's check
		// (Windows without VSS: 0.72 review R1-5); outside the lock.
		walked = pinWalked(a.src(p), a.src(p) == p, fi)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.stats.Files++
	a.stats.Bytes += size
	switch {
	case reuse:
		a.stats.FilesSkipped++
		a.progressLocked(p)
		return nil, false, nil
	case cloud:
		return nil, false, a.skipCloudOnlyLocked(p, size, false, false)
	}
	if parent != nil {
		a.stats.FilesChanged++
	} else {
		a.stats.FilesNew++
	}
	// Counted as being read from now on (also while it waits for a reader),
	// so the progress never goes back.
	cur := &curFile{size: size, walked: walked}
	a.inflight[cur] = struct{}{}
	a.progressLocked(p)
	return cur, true, nil
}

// readFile reads the content of the file at p with rd and saves its chunks
// into n.Content. Several readers run at once, each on its own file.
func (a *Archiver) readFile(ctx context.Context, rd *fileReader, cur *curFile, p string, n *repo.Node, parent *repo.Node) error {
	size := n.Size
	// No longer being read (done, failed or left out): prepareFile counted it
	// as being read. A cloud-only file leaves the counts in the same step.
	done := func() {
		a.mu.Lock()
		delete(a.inflight, cur)
		a.mu.Unlock()
	}
	defer done()
	cloudOnly := func() error {
		a.mu.Lock()
		defer a.mu.Unlock()
		delete(a.inflight, cur)
		return a.skipCloudOnlyLocked(p, size, true, parent != nil)
	}

	f, err := openSource(a.src(p))
	if err != nil {
		if inCloudLive(p) {
			return cloudOnly()
		}
		return err
	}
	defer f.Close()
	if osf, ok := f.(*os.File); ok && cur.walked != nil {
		if err := sameAsWalked(osf, cur.walked); err != nil {
			return err
		}
	}
	rd.chk.Reset(f, a.r.ChunkerPolynomial())
	var read uint64
	// Chunks are hashed on goroutines of their own while the next ones are
	// read and cut, and saved in file order: one core did all of it before
	// (about 100 MB/s on gtawelt's test host, #71).
	type chunk struct {
		data []byte
		id   repo.ID
		done chan struct{}
	}
	var queue []*chunk
	defer func() { // no hashing goroutine outlives the file
		for _, c := range queue {
			<-c.done
		}
	}()
	saveFirst := func() error {
		c := queue[0]
		<-c.done
		queue = queue[1:]
		id, _, err := a.bw.SaveHashed(ctx, repo.DataBlob, c.id, c.data)
		if err != nil {
			return &repoError{err}
		}
		n.Content = append(n.Content, id)
		return nil
	}
	for {
		c, err := rd.chk.Next(rd.buf)
		if err == io.EOF {
			break
		}
		if err != nil {
			if inCloudLive(p) {
				return cloudOnly()
			}
			return err
		}
		read += uint64(c.Length)
		// Counted as it is read, also when the file fails later: the
		// progress of a large file moves, at most every progressEvery.
		a.mu.Lock()
		a.stats.BytesRead += uint64(c.Length)
		cur.read = read
		if a.opts.Progress != nil && time.Since(a.lastProgress) >= progressEvery {
			a.progressLocked(p)
		}
		a.mu.Unlock()
		ch := &chunk{data: append([]byte(nil), c.Data...), done: make(chan struct{})}
		go func() {
			ch.id = repo.Hash(ch.data)
			close(ch.done)
		}()
		queue = append(queue, ch)
		if len(queue) > hashAhead(a.bw.Workers(), cap(a.readers)) {
			if err := saveFirst(); err != nil {
				return err
			}
		}
	}
	for len(queue) > 0 {
		if err := saveFirst(); err != nil {
			return err
		}
	}
	if read != size {
		// File changed while reading; the stored content is what we read.
		n.Size = read
		a.mu.Lock()
		a.stats.Bytes = a.stats.Bytes - size + read
		delete(a.inflight, cur)
		a.stats.FilesChangedWhileRead++
		if a.opts.ChangedWhileRead != nil {
			a.opts.ChangedWhileRead(p)
		}
		a.mu.Unlock()
	}
	if parent == nil && a.moved != nil {
		a.moved.Add(a.bw.Fresh, n.Content)
	}
	return nil
}

// sameChangeTime compares the change times of a file in two backups; one
// that was not recorded (older snapshots, Windows) does not count.
func sameChangeTime(prev, cur int64) bool {
	return prev == 0 || cur == 0 || prev == cur
}

func (a *Archiver) allBlobsKnown(ids []repo.ID) bool {
	idx := a.r.Index()
	for _, id := range ids {
		if !idx.Reusable(repo.BlobHandle{Type: repo.DataBlob, ID: id}) {
			return false
		}
	}
	return true
}

// maxWriteWorkers bounds the compression workers of a run: each holds up to
// two blobs, and the readers queue that many chunks for hashing.
const maxWriteWorkers = 16

// writeWorkers is how many blobs a run compresses at once: twice the files
// read at once (several readers keep more than one core each busy with
// compressing, #88 P4), at least the default (the CPUs, at most 4) so that
// one large file read alone is still compressed in parallel, and never more
// than the CPUs Go may use or maxWriteWorkers.
func writeWorkers(readers int) int {
	if readers <= 0 {
		readers = FileReaders()
	}
	return min(runtime.GOMAXPROCS(0), max(repo.DefaultWriteWorkers(), min(2*readers, maxWriteWorkers)))
}

// hashAhead is how many chunks one reader hashes ahead of saving them: as
// many as before the workers grew with the readers (the default, or the
// readers when there are more), so that more workers do not multiply the
// chunks every reader holds.
func hashAhead(workers, readers int) int {
	return min(workers, max(repo.DefaultWriteWorkers(), readers))
}

// volumeMountTarget tells whether a link's target is a whole Windows volume
// (a mount point), not a folder.
func volumeMountTarget(target string) bool {
	t := strings.ToLower(strings.ReplaceAll(target, `/`, `\`))
	t = strings.TrimPrefix(strings.TrimPrefix(t, `\\?\`), `\??\`)
	return strings.HasPrefix(t, `volume{`) && strings.Contains(strings.TrimSuffix(t, `\`), `}`) && !strings.Contains(strings.TrimSuffix(t, `\`), `}\`)
}

// clusterStorage tells whether p is a shared volume of a Hyper-V cluster
// (C:\ClusterStorage\Volume1): Windows mounts it there on every node, and it
// holds VMs, which have their own backup.
func clusterStorage(p string) bool {
	_, rest, ok := strings.Cut(filepath.ToSlash(p), ":/")
	return ok && len(rest) > 15 && strings.EqualFold(rest[:15], "ClusterStorage/")
}

// volumeIsSource tells whether a source of this backup is on the volume a
// mount point leads to: then the volume is backed up through that source.
func (a *Archiver) volumeIsSource(target string) bool {
	guid := func(s string) string {
		_, g, _ := strings.Cut(strings.ToLower(s), "volume{")
		g, _, _ = strings.Cut(g, "}")
		return g
	}
	for _, p := range a.opts.Paths {
		if v := filepath.VolumeName(p); v != "" {
			if g := guid(fsutil.VolumeGUID(v)); g != "" && g == guid(target) {
				return true
			}
		}
	}
	return false
}
