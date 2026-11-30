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
	"time"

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
	Hostname string
	Version  string
	// Excludes are glob patterns matched against the base name (*.tmp,
	// node_modules); a pattern with a path separator is matched against the
	// full path (/srv/data/cache, C:\Data\Temp\*).
	Excludes []string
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
}

// Archiver performs one backup run.
type Archiver struct {
	r     *repo.Repository
	bw    *repo.BlobWriter // the chunks and trees of the run
	opts  Options
	stats repo.SnapshotStats
	buf   []byte
	chk   *chunker.Chunker
	// snaps are the snapshots the sources are read from (nil: none).
	snaps snapshotSet
	// parentDev is the file system of the directory being archived
	// (OneFileSystem).
	parentDev *uint64
	// pseudo are mount points of kernel file systems (Linux): kept as empty
	// folders, never read.
	pseudo map[string]bool
	// skips are system folders kept empty (macOS: caches, swap, other
	// volumes; systemSkips), except roots, the paths the job names.
	skips *skipSet
	roots []string
	// links maps hard link keys to the first stored node.
	links map[string]*repo.Node
	// cur is the file being read and lastProgress the time of the last
	// Progress call: the progress moves inside a large file too (#88).
	cur          curFile
	lastProgress time.Time
}

// curFile is the file archiveFile works on, with the bytes read of it.
type curFile struct {
	active     bool
	size, read uint64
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
	a.lastProgress = time.Now()
	st := a.stats
	if a.cur.active {
		st.Files--
		st.Bytes = st.Bytes - a.cur.size + min(a.cur.read, a.cur.size)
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
		p, err := findParent(ctx, r, opts.Hostname, abs, opts.Tags)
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
		buf:    make([]byte, chunker.MaxSize),
		chk:    chunker.New(nil, r.ChunkerPolynomial()),
		pseudo: pseudoMounts(),
		skips:  systemSkips(abs),
		roots:  abs,
	}
	// Chunks and trees are compressed and encrypted on several goroutines
	// and reach the packs in the order they were saved.
	bw, err := repo.NewBlobWriter(ctx, r, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = bw.Close() }()
	a.bw = bw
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
		n, ok, err := a.archivePath(ctx, "/", "", pnode)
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
		buf:    make([]byte, chunker.MaxSize),
		chk:    chunker.New(nil, r.ChunkerPolynomial()),
		pseudo: pseudoMounts(),
		skips:  systemSkips([]string{dir}),
		roots:  []string{dir},
	}
	bw, err := repo.NewBlobWriter(ctx, r, 0)
	if err != nil {
		return repo.Node{}, a.stats, err
	}
	defer func() { _ = bw.Close() }()
	a.bw = bw
	n, ok, err := a.archivePath(ctx, dir, name, parent)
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

// The parent is the newest snapshot of the host with the same paths; else
// the newest of the same job (tag job:N), whose paths changed because a
// {users} or wildcard source now finds other folders. Unchanged files are
// found by their path in either.
func findParent(ctx context.Context, r *repo.Repository, host string, paths, tags []string) (*repo.Snapshot, error) {
	sns, err := r.ListSnapshots(ctx)
	if err != nil {
		return nil, err
	}
	for i := len(sns) - 1; i >= 0; i-- {
		sn := sns[i]
		if sn.Hostname == host && equalStrings(sn.Paths, paths) {
			return sn, nil
		}
	}
	for _, t := range tags {
		if !strings.HasPrefix(t, "job:") || t == "job:0" {
			continue
		}
		for i := len(sns) - 1; i >= 0; i-- {
			if sn := sns[i]; sn.Hostname == host && slices.Contains(sn.Tags, t) {
				return sn, nil
			}
		}
	}
	return nil, nil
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
			n, ok, err := a.archivePath(ctx, child.realPath, name, pnode)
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

func (a *Archiver) addError(path string, err error) {
	a.stats.Errors = append(a.stats.Errors, fmt.Sprintf("%s: %v", path, err))
}

func (a *Archiver) excluded(p, name string) bool {
	for _, pat := range a.opts.Excludes {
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
func (a *Archiver) archivePath(ctx context.Context, p, name string, parent *repo.Node) (repo.Node, bool, error) {
	if err := ctx.Err(); err != nil {
		return repo.Node{}, false, err
	}
	fi, err := os.Lstat(a.src(p))
	if err != nil {
		a.addError(p, err)
		return repo.Node{}, false, nil
	}
	n := repo.Node{
		Name:     name,
		Mode:     uint32(fi.Mode()),
		ModTime:  fi.ModTime().UTC(),
		WinAttrs: fsutil.WinAttrs(fi),
	}
	if runtime.GOOS != "windows" {
		n.Unix = unixMeta(a.src(p), fi)
	}
	switch {
	case fi.Mode().IsRegular():
		n.Type = repo.NodeFile
		if err := a.archiveFile(ctx, p, fi, &n, parent); err != nil {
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
			a.addError(p, err)
			return n, false, nil
		}
		return n, true, nil

	case fi.IsDir():
		n.Type = repo.NodeDir
		a.stats.Dirs++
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
		entries, err := os.ReadDir(a.src(p))
		if err != nil {
			a.addError(p, err)
			// Keep the directory itself so the structure is restorable.
		}
		t := &repo.Tree{}
		for _, e := range entries {
			if a.excluded(filepath.Join(p, e.Name()), e.Name()) {
				continue
			}
			var pn *repo.Node
			if ptree != nil {
				pn = ptree.Find(e.Name())
			}
			child, ok, err := a.archivePath(ctx, filepath.Join(p, e.Name()), e.Name(), pn)
			if err != nil {
				return n, false, err
			}
			if ok {
				t.Nodes = append(t.Nodes, child)
			}
		}
		t.Sort()
		id, err := a.bw.SaveTree(ctx, t)
		if err != nil {
			return n, false, err
		}
		n.Subtree = &id
		return n, true, nil

	case fi.Mode()&fs.ModeSymlink != 0 || fi.Mode()&fs.ModeIrregular != 0:
		target, err := os.Readlink(a.src(p))
		if err != nil {
			a.addError(p, fmt.Errorf("unsupported special file: %w", err))
			return n, false, nil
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

// repoError marks failures of the repository (not of the source file);
// these abort the backup instead of being recorded per file.
type repoError struct{ err error }

func (e *repoError) Error() string { return e.err.Error() }

// openSource opens a file to back up; tests replace it.
var openSource = func(p string) (io.ReadCloser, error) { return os.Open(p) } // #nosec G304 -- a file the job backs up

func (a *Archiver) archiveFile(ctx context.Context, p string, fi fs.FileInfo, n *repo.Node, parent *repo.Node) (err error) {
	size := uint64(fi.Size()) // #nosec G115 -- file sizes and counts are not negative
	n.Size = size
	a.stats.Files++
	a.stats.Bytes += size
	a.cur = curFile{active: true, size: size}
	defer func() { a.cur = curFile{} }()
	a.progress(p)

	// Further hard links of a file already stored share its content.
	if n.Unix != nil && n.Unix.LinkKey != "" {
		if l, ok := a.links[n.Unix.LinkKey]; ok && l.Size == size && (len(l.Content) > 0 || size == 0) {
			n.Content = l.Content
			a.stats.FilesSkipped++
			return nil
		}
		defer func() {
			// Only a file read completely is shared: after a failed read n
			// holds the chunks read so far, and the next name of the file
			// took them as its whole content, counted as unchanged (MED 3).
			// That name is read itself instead.
			if err != nil {
				return
			}
			if a.links == nil {
				a.links = map[string]*repo.Node{}
			}
			cp := *n
			a.links[n.Unix.LinkKey] = &cp
		}()
	}
	if parent != nil && parent.Type == repo.NodeFile && parent.Size == size &&
		parent.ModTime.Equal(n.ModTime) && a.allBlobsKnown(parent.Content) {
		n.Content = parent.Content
		a.stats.FilesSkipped++
		return nil
	}
	// Content only in the cloud and not in the previous backup: never
	// opened (cloud.go).
	if inCloud(fi, n) {
		return a.skipCloudOnly(p, size, false, false)
	}
	if parent != nil {
		a.stats.FilesChanged++
	} else {
		a.stats.FilesNew++
	}

	f, err := openSource(a.src(p))
	if err != nil {
		if inCloudLive(p) {
			return a.skipCloudOnly(p, size, true, parent != nil)
		}
		return err
	}
	defer f.Close()
	a.chk.Reset(f, a.r.ChunkerPolynomial())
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
		c, err := a.chk.Next(a.buf)
		if err == io.EOF {
			break
		}
		if err != nil {
			if inCloudLive(p) {
				return a.skipCloudOnly(p, size, true, parent != nil)
			}
			return err
		}
		read += uint64(c.Length)
		// Counted as it is read, also when the file fails later: the
		// progress of a large file moves, at most every progressEvery.
		a.stats.BytesRead += uint64(c.Length)
		a.cur.read = read
		if a.opts.Progress != nil && time.Since(a.lastProgress) >= progressEvery {
			a.progress(p)
		}
		ch := &chunk{data: append([]byte(nil), c.Data...), done: make(chan struct{})}
		go func() {
			ch.id = repo.Hash(ch.data)
			close(ch.done)
		}()
		queue = append(queue, ch)
		if len(queue) > a.bw.Workers() {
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
		a.stats.Bytes = a.stats.Bytes - size + read
	}
	return nil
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
