// Package restorer writes snapshot contents back to the filesystem.
package restorer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/fsutil"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/restic/chunker"
)

// Options configure a restore.
type Options struct {
	// Target is the directory to restore into. The snapshot's full path
	// layout is recreated below it (Target/C/Users/...). If empty, files are
	// restored to their original locations.
	Target string
	// Into, if set, is the opened folder to restore into instead of Target;
	// the entries of the snapshot folder From (nil: its root) go right into
	// it. The caller closes it.
	Into *fsutil.Dir
	From []string
	// MaxBytes, if set, refuses a selection of more than that.
	MaxBytes uint64
	// Include limits the restore to these snapshot paths and everything
	// below them. Accepts OS paths ("C:\Users\a") or snapshot paths ("C/Users/a").
	Include []string
	// IncludeComps are snapshot paths given as their components, for names
	// that hold a slash or backslash themselves (#128: the restore test
	// passes the files it picked this way).
	IncludeComps [][]string
	// Verify re-reads every restored file and compares it with the snapshot.
	Verify bool
	// Progress, if set, is called for each restored file.
	Progress func(path string, s *Stats)
	// Private restores files and folders as the agent user's own with no
	// access for anyone else (files 0600, folders 0700), without the
	// owner, permissions, extended attributes (ACLs) and flags of the
	// backup; links and special files are not restored (listed as errors).
	// It is for staging folders whose files the agent itself reads back as
	// root, but that another account wrote at backup time: with their
	// recorded owner (postgres for PostgreSQL's cluster backup) that
	// account could swap a file while root unpacks it (NEW-1), and with
	// its recorded mode or ACL a setuid bit or a write entry would come
	// back on a file of root.
	Private bool
	// Elsewhere: the files do not go back in place on the computer they
	// were backed up from (another folder or another agent). Files lose
	// their setuid and setgid bits and their file capabilities
	// (security.capability), and device nodes are not restored (counted in
	// Stats.DevicesSkipped): a backup of another computer, or files put
	// into a folder another user can reach, must not bring a program that
	// runs as root or a raw disk device (0.78 review S4). The console's
	// file restores set it; a restore in place, a system restore and bare
	// metal do not.
	Elsewhere bool
	// SkipAgentConfig leaves the configuration files of a BackupZit agent
	// out (fsutil.IsAgentConfigPath), listed as skipped: backups made
	// before 0.71 hold the agent's secret (X2). Restores the console asks
	// for set it; a system restore does not.
	SkipAgentConfig bool
	// Leave, if set, leaves out the nodes it reports true for, with
	// everything below them, without an error: the recovery of an
	// interrupted backup leaves out the files whose data never reached the
	// storage (#151).
	Leave func(n *repo.Node) bool
	// SafeNames writes an entry whose name Windows cannot hold (a Linux
	// name with ':', #180) under a safe name of its own instead of
	// skipping it: for restore tests, which verify the content and remove
	// the files again. A real restore reports such names and skips them.
	SafeNames bool
	// CheckSpace compares the free space of each file system the restore
	// writes to with the size of the selected files before anything is
	// written, and fails with ErrNotEnoughSpace if one has too little
	// (#163). File systems that compress (ZFS, btrfs) or whose free space
	// cannot be read are not checked.
	CheckSpace bool
}

// Stats summarises a restore.
type Stats struct {
	Files         uint64
	Dirs          uint64
	Symlinks      uint64
	Bytes         uint64
	FilesVerified uint64
	// DevicesSkipped counts the device nodes Options.Elsewhere left out.
	DevicesSkipped uint64 `json:",omitempty"`
	// PrivilegesRemoved counts the files Options.Elsewhere restored without
	// their setuid or setgid bit or file capabilities (X4).
	PrivilegesRemoved uint64 `json:",omitempty"`
	Duration          time.Duration
	Errors            []string
}

type restorer struct {
	r       *repo.Repository
	opts    Options
	include [][]string
	// unmet are the includes that no entry of the backup met yet, by their
	// place in include, with the path as it was asked for (noteMet).
	unmet map[int]string
	stats Stats
	buf   []byte
	chk   *chunker.Chunker
	// links maps hard link keys to the first restored file.
	links map[string]firstLink
	// lsrc is the folder of the first file linked to last (lsrcPath).
	lsrc     *fsutil.Dir
	lsrcPath string
	// dir is set by RunDir: the first level holds ordinary folders, not
	// volume roots.
	dir bool
	// winSource: the snapshot is of a Windows computer (windowsSnapshot):
	// its names are NTFS names and restored as before, without the check
	// of #180 for Linux and macOS names (an NTFS name may end in a dot).
	winSource bool
}

// Run restores sn according to opts.
func Run(ctx context.Context, r *repo.Repository, sn *repo.Snapshot, opts Options) (*Stats, error) {
	rs := &restorer{r: r, opts: opts, winSource: windowsSnapshot(sn)}
	defer rs.closeLinkSource()
	for _, inc := range opts.Include {
		comps, err := fsutil.ParseSnapshotPath(inc)
		if err != nil {
			return nil, err
		}
		rs.include = append(rs.include, comps)
	}
	rs.include = append(rs.include, opts.IncludeComps...)
	rs.unmet = make(map[int]string, len(rs.include))
	for i, inc := range rs.include {
		if len(inc) == 0 {
			continue // everything
		}
		rs.unmet[i] = strings.Join(inc, "/")
		if i < len(opts.Include) {
			rs.unmet[i] = opts.Include[i]
		}
	}
	if opts.Into != nil {
		rs.opts.Target, opts.Target = opts.Into.Path(), opts.Into.Path()
	}
	if opts.MaxBytes > 0 {
		root, err := r.LoadTree(ctx, sn.Tree)
		if err != nil {
			return nil, fmt.Errorf("load root tree: %w", err)
		}
		if err := rs.checkSize(ctx, root, nil, new(uint64)); err != nil {
			return nil, err
		}
	}
	if opts.CheckSpace {
		root, err := r.LoadTree(ctx, sn.Tree)
		if err != nil {
			return nil, fmt.Errorf("load root tree: %w", err)
		}
		top := "/"
		switch {
		case opts.Target != "":
			if top, err = filepath.Abs(opts.Target); err != nil {
				return nil, err
			}
			rs.opts.Target = top
		case runtime.GOOS == "windows":
			top = ""
		}
		if err := rs.checkSpace(ctx, root, top); err != nil {
			return nil, err
		}
	}
	// The folder the first level of the snapshot goes into: the restore
	// folder, or "/" at the original location (on Windows the first level
	// are the volumes, each opened on its own).
	var top *fsutil.Dir
	switch {
	case opts.Into != nil:
		top = opts.Into
	case opts.Target != "":
		abs, err := filepath.Abs(opts.Target)
		if err != nil {
			return nil, err
		}
		rs.opts.Target = abs
		if top, err = fsutil.OpenFolder(abs); err != nil {
			return nil, err
		}
	case runtime.GOOS != "windows":
		var err error
		if top, err = fsutil.OpenOriginal("/"); err != nil {
			return nil, err
		}
	}
	if top != nil && opts.Into == nil {
		defer top.Close()
	}
	if opts.Verify {
		rs.buf = make([]byte, chunker.MaxSize)
		rs.chk = chunker.New(nil, r.ChunkerPolynomial())
	}
	start := time.Now()
	root, err := r.LoadTree(ctx, sn.Tree)
	if err != nil {
		return nil, fmt.Errorf("load root tree: %w", err)
	}
	for i, c := range opts.From {
		n := root.Find(c)
		if n == nil || n.Type != repo.NodeDir || n.Subtree == nil {
			return nil, fmt.Errorf("%s is not in the backup", strings.Join(opts.From[:i+1], "/"))
		}
		if root, err = r.LoadTree(ctx, *n.Subtree); err != nil {
			return nil, err
		}
	}
	if len(opts.From) > 0 {
		rs.dir = true // its first level are ordinary folders
		for i, inc := range rs.include {
			if len(inc) <= len(opts.From) {
				return nil, errors.New("a selected path is not below the folder")
			}
			rs.include[i] = inc[len(opts.From):]
		}
	}
	if err := rs.restoreTree(ctx, root, nil, top); err != nil {
		return &rs.stats, err
	}
	if len(rs.include) > 0 && rs.stats.Files+rs.stats.Dirs+rs.stats.Symlinks == 0 {
		// Entries that matched but could not be written are errors of their
		// own (#128: a large file in a full temporary folder), not "nothing
		// matched".
		if len(rs.stats.Errors) > 0 {
			return &rs.stats, fmt.Errorf("nothing could be restored: %s", rs.stats.Errors[0])
		}
		return &rs.stats, errors.New("no snapshot entries matched the include paths")
	}
	// A path that is not in the backup beside others that are: the restore
	// must not look complete (0.88).
	for _, i := range slices.Sorted(maps.Keys(rs.unmet)) {
		rs.addError(rs.unmet[i], errNotInBackup)
	}
	rs.stats.Duration = time.Since(start)
	return &rs.stats, nil
}

// RunDir restores the contents of the directory node dir into target,
// which must exist, and gives target the node's owner, mode and attributes
// (e.g. the root of a container volume). opts.Target and opts.Include are
// not used.
func RunDir(ctx context.Context, r *repo.Repository, dir *repo.Node, target string, opts Options) (*Stats, error) {
	if dir == nil || dir.Type != repo.NodeDir || dir.Subtree == nil {
		return nil, errors.New("not a directory in the snapshot")
	}
	abs, err := filepath.Abs(target)
	if err != nil {
		return nil, err
	}
	opts.Target, opts.Include = abs, nil
	rs := &restorer{r: r, opts: opts, dir: true}
	defer rs.closeLinkSource()
	if opts.Verify {
		rs.buf = make([]byte, chunker.MaxSize)
		rs.chk = chunker.New(nil, r.ChunkerPolynomial())
	}
	top, err := fsutil.OpenFolder(abs)
	if err != nil {
		return nil, err
	}
	defer top.Close()
	start := time.Now()
	t, err := r.LoadTree(ctx, *dir.Subtree)
	if err != nil {
		return nil, fmt.Errorf("load root tree: %w", err)
	}
	relock := unlockDir(top) // applySelfMeta sets its stored flags again
	if err := rs.restoreTree(ctx, t, nil, top); err != nil {
		relock()
		return &rs.stats, err
	}
	for _, err := range applySelfMeta(top, rs.meta(dir)) {
		rs.addError(abs, err)
	}
	rs.stats.Dirs++
	rs.stats.Duration = time.Since(start)
	return &rs.stats, nil
}

// checkSize adds up the selected files and fails above Options.MaxBytes.
func (rs *restorer) checkSize(ctx context.Context, t *repo.Tree, prefix []string, sum *uint64) error {
	for i := range t.Nodes {
		n := &t.Nodes[i]
		comps := append(append([]string(nil), prefix...), n.Name)
		selected, descend := rs.match(comps, nil)
		if n.Type == repo.NodeFile && selected {
			if *sum += n.Size; *sum > rs.opts.MaxBytes {
				return fmt.Errorf("the selected files have more than %d MiB, the most one restore may have", rs.opts.MaxBytes>>20)
			}
		}
		if n.Type == repo.NodeDir && n.Subtree != nil && (selected || descend) {
			st, err := rs.r.LoadTree(ctx, *n.Subtree)
			if err != nil {
				return err
			}
			if err := rs.checkSize(ctx, st, comps, sum); err != nil {
				return err
			}
		}
	}
	return nil
}

// match reports whether comps should be restored (selected) and whether
// anything below it could be (descend). names holds the names of the
// folder of comps' last component (Windows only, see entries).
func (rs *restorer) match(comps []string, names map[string]bool) (selected, descend bool) {
	if len(rs.include) == 0 {
		return true, true
	}
	fold := runtime.GOOS == "windows"
	for _, inc := range rs.include {
		if !samePath(comps, inc, names, fold) {
			continue
		}
		if len(comps) >= len(inc) {
			return true, true // at or below an include
		}
		descend = true // ancestor of an include
	}
	return false, descend
}

// errNotInBackup: a path that was asked for matched nothing.
var errNotInBackup = errors.New("not in the backup, nothing was restored for it")

// noteMet takes the includes that name the entry comps off unmet.
func (rs *restorer) noteMet(comps []string, names map[string]bool) {
	for i := range rs.unmet {
		if inc := rs.include[i]; len(inc) == len(comps) && samePath(comps, inc, names, runtime.GOOS == "windows") {
			delete(rs.unmet, i)
		}
	}
}

// notReached takes the includes below the folder comps off unmet: it is an
// error itself, and nobody looked whether they are in the backup.
func (rs *restorer) notReached(comps []string) {
	for i := range rs.unmet {
		if inc := rs.include[i]; len(inc) > len(comps) && samePath(comps, inc, nil, runtime.GOOS == "windows") {
			delete(rs.unmet, i)
		}
	}
}

// samePath reports whether comps and inc agree on their common components:
// case-insensitively if fold is set, except that the last component of
// comps must match exactly if its folder holds inc's name exactly (names),
// so that "Mail" does not also pick "mail" (#166).
func samePath(comps, inc []string, names map[string]bool, fold bool) bool {
	last := len(comps) - 1
	for i := range min(len(comps), len(inc)) {
		a, b := comps[i], inc[i]
		if a == b {
			continue
		}
		if !fold || (i == last && names[b]) || !strings.EqualFold(a, b) {
			return false
		}
	}
	return true
}

func (rs *restorer) dest(comps []string) string {
	if rs.opts.Target == "" {
		return fsutil.OriginalPath(comps)
	}
	return filepath.Join(append([]string{rs.opts.Target}, comps...)...)
}

func (rs *restorer) addError(p string, err error) {
	rs.stats.Errors = append(rs.stats.Errors, fmt.Sprintf("%s: %v", p, err))
}

// errPrivateKind: a Private restore writes files and folders only.
var errPrivateKind = errors.New("not a file or folder, not restored here")

// meta is the metadata a restored entry gets: the node's own, or with
// Options.Private only its time, no owner (the agent's user keeps it) and
// no access for others.
func (rs *restorer) meta(n *repo.Node) *repo.Node {
	if !rs.opts.Private {
		if rs.opts.Elsewhere && n.Type != repo.NodeDir {
			return elsewhereMeta(n)
		}
		return n
	}
	m := repo.Node{Name: n.Name, Type: n.Type, ModTime: n.ModTime, Mode: 0o600}
	if n.Type == repo.NodeDir {
		m.Mode = uint32(fs.ModeDir | 0o700)
	}
	return &m
}

// elsewhereMeta is the metadata of n for Options.Elsewhere: without the
// setuid and setgid bits and without file capabilities. A folder keeps its
// setgid bit (new files take its group; nothing runs with it).
func elsewhereMeta(n *repo.Node) *repo.Node {
	m := *n
	m.Mode &^= uint32(fs.ModeSetuid | fs.ModeSetgid)
	if n.Unix != nil {
		if _, ok := n.Unix.Xattrs[capabilityXattr]; ok {
			u := *n.Unix
			u.Xattrs = make(map[string][]byte, len(n.Unix.Xattrs))
			for k, v := range n.Unix.Xattrs {
				if k != capabilityXattr {
					u.Xattrs[k] = v
				}
			}
			m.Unix = &u
		}
	}
	return &m
}

// privileged tells whether n runs with more rights than its user's: a
// setuid or setgid bit or file capabilities.
func privileged(n *repo.Node) bool {
	if n.Mode&uint32(fs.ModeSetuid|fs.ModeSetgid) != 0 {
		return true
	}
	if n.Unix != nil {
		_, ok := n.Unix.Xattrs[capabilityXattr]
		return ok
	}
	return false
}

// capabilityXattr holds the file capabilities of a Linux program: like a
// setuid bit, they give it rights of root when it runs.
const capabilityXattr = "security.capability"

// restoreTree restores the entries of t, which belong into the folder dir
// (the folder of prefix). dir is nil only above the volumes on Windows at
// the original location (no folder holds "C" or "UNC").
func (rs *restorer) restoreTree(ctx context.Context, t *repo.Tree, prefix []string, dir *fsutil.Dir) error {
	entries := rs.entries(t, prefix, dir)
	// The files between two folders are read as one run (fileRun): while
	// one is written, the data of the next ones is on its way.
	var run *fileRun
	defer func() { run.close() }()
	for i := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		e := &entries[i]
		if e.skip != nil {
			rs.addError(e.skipPath, e.skip)
			rs.notReached(append(prefix[:len(prefix):len(prefix)], e.n.Name))
			continue
		}
		if e.ignore {
			continue
		}
		n, selected := e.n, e.selected
		// comps are the snapshot's names (what the include paths match);
		// name is the entry's name on disk (another one with SafeNames).
		comps := append(append([]string(nil), prefix...), n.Name)
		name := e.diskName()
		dst := rs.dest(comps)
		switch n.Type {
		case repo.NodeDir:
			// The run before the folder is done: the folder's files have
			// runs of their own, so only one run reads at a time.
			run.close()
			run = nil
			sub, err := rs.openSub(dir, comps, name, dst, selected)
			if err != nil {
				rs.addError(dst, err)
				rs.notReached(comps)
				continue
			}
			// A folder locked by an earlier restore takes no new entries
			// (macOS only; relock: its flags back when its metadata is not set).
			relock := unlockDir(sub)
			metaSet := false
			if n.Subtree != nil {
				st, err := rs.r.LoadTree(ctx, *n.Subtree)
				if err == nil {
					err = rs.restoreTree(ctx, st, comps, sub)
				} else if ctx.Err() == nil {
					// What is in this folder is lost; the rest is restored.
					rs.addError(dst, fmt.Errorf("the list of this folder cannot be read, nothing in it is restored: %w", err))
					rs.notReached(comps)
					err = nil
				}
				if err != nil {
					if sub != nil {
						relock()
						_ = sub.Close()
					}
					return err
				}
			}
			if selected {
				rs.stats.Dirs++
				// A volume root ("C") keeps the attributes of the folder: C:\ is
				// hidden and system, which would hide everything restored below it.
				if sub != nil && (len(comps) > 1 || rs.dir || runtime.GOOS != "windows") {
					setTimes := len(comps) > 1 || rs.dir
					for _, err := range applyDirMeta(dir, sub, name, rs.meta(n), setTimes) {
						rs.addError(dst, err)
					}
					metaSet = setTimes // flags are set with the times
				}
			}
			if sub != nil {
				if !metaSet {
					relock()
				}
				_ = sub.Close()
			}
		case repo.NodeFile:
			if !selected {
				continue
			}
			if n.Unix != nil && n.Unix.LinkKey != "" {
				if first, ok := rs.links[n.Unix.LinkKey]; ok {
					if err := rs.linkTo(dir, name, first); err == nil {
						rs.stats.Files++
						continue
					}
					// Fall back to a copy (e.g. across file systems).
				}
			}
			if run == nil || i >= run.end {
				run.close()
				run = rs.newRun(ctx, entries, i)
			}
			id, err := rs.restoreFile(ctx, dir, name, dst, n, run.loader(i))
			if err != nil {
				rs.addError(dst, err)
				continue
			}
			if n.Unix != nil && n.Unix.LinkKey != "" {
				if rs.links == nil {
					rs.links = map[string]firstLink{}
				}
				if _, ok := rs.links[n.Unix.LinkKey]; !ok {
					rs.links[n.Unix.LinkKey] = firstLink{dst, id}
				}
			}
			if rs.opts.Verify {
				if err := rs.verifyFile(dir, name, n); err != nil {
					rs.addError(dst, fmt.Errorf("verify: %w", err))
				} else {
					rs.stats.FilesVerified++
				}
			}
		case repo.NodeSymlink:
			if !selected {
				continue
			}
			if rs.opts.Private {
				rs.addError(dst, errPrivateKind)
				continue
			}
			if err := dir.Symlink(n.LinkTarget, name); err != nil {
				rs.addError(dst, err)
				continue
			}
			rs.stats.Symlinks++
			for _, err := range applyLinkMeta(dir, name, n) {
				rs.addError(dst, err)
			}
		case repo.NodeDev, repo.NodeFifo:
			if !selected {
				continue
			}
			if rs.opts.Private {
				rs.addError(dst, errPrivateKind)
				continue
			}
			if rs.opts.Elsewhere && n.Type == repo.NodeDev {
				rs.stats.DevicesSkipped++
				continue
			}
			for _, err := range makeSpecialAt(dir, name, rs.meta(n)) {
				rs.addError(dst, err)
			}
		default:
			rs.addError(dst, fmt.Errorf("unknown node type %q", n.Type))
		}
	}
	return nil
}

// openSub opens the folder of comps (dst) for restoring into it, creating
// it as name: in dir, or from the volume root for the first folders on Windows at
// the original location. Below a restore folder a link where a folder
// belongs is replaced by a real folder: one put there by root in a
// container, or by a forged backup, would send the restored files where it
// points. At the original location a link of the system (owned by root or
// the agent's user, e.g. /bin -> usr/bin; on Windows SYSTEM, TrustedInstaller
// or an administrator) is followed; one of another user is not. A nil
// folder with no error: a level above the shares of a UNC path. A selected
// folder the restore creates is private (0700) until applyDirMeta gives it
// its own mode after its contents (MED 17); one above the selection keeps
// 0755.
func (rs *restorer) openSub(dir *fsutil.Dir, comps []string, name, dst string, selected bool) (*fsutil.Dir, error) {
	original := rs.opts.Target == "" && !rs.dir
	if original && runtime.GOOS == "windows" {
		switch {
		case len(comps) == 1 && len(comps[0]) == 1: // a volume: "C" is C:\
			return fsutil.OpenOriginal(dst)
		case comps[0] == "UNC" && len(comps) < 3:
			return nil, nil
		case comps[0] == "UNC" && len(comps) == 3: // \server\share
			return fsutil.OpenOriginal(dst)
		}
	}
	if dir == nil {
		return nil, errors.New("not inside a folder, skipped")
	}
	if selected {
		return dir.SubPrivate(name, original)
	}
	return dir.Sub(name, original)
}

// openDirOf opens the folder p again (for a hard link to a file restored
// earlier), the same way as while restoring.
func (rs *restorer) openDirOf(p string) (*fsutil.Dir, error) {
	if rs.opts.Target == "" && !rs.dir {
		return fsutil.OpenOriginal(p)
	}
	rel, err := filepath.Rel(rs.opts.Target, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, fmt.Errorf("%s is outside the restore folder", p)
	}
	var d *fsutil.Dir
	if rs.opts.Into != nil { // through the opened folder, not by its name again
		d, err = rs.opts.Into.Again()
	} else {
		d, err = fsutil.OpenFolder(rs.opts.Target)
	}
	if err != nil {
		return nil, err
	}
	if rel == "." {
		return d, nil
	}
	for _, c := range strings.Split(rel, string(filepath.Separator)) {
		next, err := d.Sub(c, false)
		_ = d.Close()
		if err != nil {
			return nil, err
		}
		d = next
	}
	return d, nil
}

// linkTo creates name in dir as a hard link to the file restored at first.
// firstLink is the first restored file of a set of hard links.
type firstLink struct {
	path string
	id   fsutil.FileID
}

// linkTo creates name in dir as a hard link to the file restored first;
// the folder of that file stays open for the next link to it.
func (rs *restorer) linkTo(dir *fsutil.Dir, name string, first firstLink) error {
	fd := filepath.Dir(first.path)
	if rs.lsrc == nil || rs.lsrcPath != fd {
		rs.closeLinkSource()
		src, err := rs.openDirOf(fd)
		if err != nil {
			return err
		}
		rs.lsrc, rs.lsrcPath = src, fd
	}
	return dir.LinkFrom(rs.lsrc, filepath.Base(first.path), name, first.id)
}

func (rs *restorer) closeLinkSource() {
	if rs.lsrc != nil {
		_ = rs.lsrc.Close()
		rs.lsrc, rs.lsrcPath = nil, ""
	}
}

func validName(n string) bool {
	if n == "" || n == "." || n == ".." || strings.ContainsRune(n, 0) || strings.ContainsRune(n, '/') {
		return false
	}
	// A backslash is an ordinary character in Unix names (systemd units such
	// as system-systemd\x2dcryptsetup.slice) but a separator on Windows.
	return runtime.GOOS != "windows" || !strings.ContainsRune(n, '\\')
}

// restoreFile writes the file name in dir and returns its identity (for hard
// links to it). load, if not nil, returns the file's chunk i (from the run
// of files it belongs to).
func (rs *restorer) restoreFile(ctx context.Context, dir *fsutil.Dir, name, dst string, n *repo.Node, load func(i int) ([]byte, error)) (fsutil.FileID, error) {
	dir.ClearReadOnly(name)
	// Created exclusively in the opened folder under a random name: a file
	// or link there (e.g. put there by root in a container) is never
	// written through.
	var none fsutil.FileID
	f, tmp, err := dir.CreatePart()
	if err != nil {
		return none, err
	}
	fail := func(err error) (fsutil.FileID, error) {
		_ = f.Close()
		_ = dir.Remove(tmp)
		return none, err
	}
	var written uint64
	// Only a file that was sparse is marked sparse again: Hyper-V refuses
	// a sparse VHD/VHDX ("must not be sparse"), and backups before 0.57
	// did not record the attribute (those files stay as they were
	// restored before).
	marked := n.WinAttrs&fsutil.AttrSparse == 0 // true: nothing to mark
	var holes []fsutil.Hole
	// Outside a run, the chunks of a larger file are read a few at a time
	// (on shares and object stores a read waits mostly on the network,
	// #71); a file of one chunk is read as before.
	if load == nil {
		load = func(i int) ([]byte, error) { return rs.r.LoadBlob(ctx, repo.DataBlob, n.Content[i]) }
		if len(n.Content) > 1 {
			ra := rs.r.ReadAhead(ctx, n.Content, func(int) bool { return true })
			defer ra.Close()
			load = ra.Get
		}
	}
	for i, id := range n.Content {
		data, err := load(i)
		if err != nil {
			// Missing/corrupt repository data: report but keep restoring others.
			return fail(fmt.Errorf("blob %s: %w", id.Short(), err))
		}
		// A chunk of zeros is skipped instead of written: sparse files
		// (VM images, databases) stay sparse instead of taking their full
		// size; the file system reads the hole as zeros.
		if allZero(data) {
			if !marked {
				// Windows needs the file marked sparse before the first
				// hole; if the file system cannot, the zeros are written.
				// In a file that is not marked NTFS writes the zeros too.
				_ = fsutil.MarkSparse(f)
				marked = true
			}
			// #nosec G115 -- file sizes are below 2^63
			if last := len(holes) - 1; last >= 0 && holes[last].Off+holes[last].N == int64(written) {
				holes[last].N += int64(len(data)) // one range for consecutive chunks of zeros
			} else {
				holes = append(holes, fsutil.Hole{Off: int64(written), N: int64(len(data))})
			}
			_, err = f.Seek(int64(len(data)), io.SeekCurrent)
		} else {
			_, err = f.Write(data)
		}
		if err != nil {
			return fail(err)
		}
		written += uint64(len(data))
	}
	// A hole at the end still needs the file's size.
	if err := f.Truncate(int64(written)); err != nil { // #nosec G115 -- file sizes are below 2^63
		return fail(err)
	}
	// Where the file system filled skipped ranges with zeros (APFS does
	// for gaps below 16 MiB), they are freed again; if it cannot, the
	// zeros stay, as before.
	_ = fsutil.PunchHoles(f, holes)
	if written != n.Size {
		return fail(fmt.Errorf("restored %d bytes, snapshot says %d", written, n.Size))
	}
	// Owner, mode, attributes and times through the file's own handle
	// (Linux), before it gets its name.
	m := rs.meta(n)
	metaErrs := applyFileMeta(f, m, true)
	id, _ := fsutil.IDOf(f)
	if err := f.Close(); err != nil {
		_ = dir.Remove(tmp)
		return none, err
	}
	if err := dir.Rename(tmp, name); err != nil {
		_ = dir.Remove(tmp)
		return none, err
	}
	metaErrs = append(metaErrs, afterRename(dir, name, id, m)...)
	for _, err := range metaErrs {
		rs.addError(dst, err)
	}
	rs.stats.Files++
	rs.stats.Bytes += written
	if rs.opts.Elsewhere && !rs.opts.Private && privileged(n) {
		rs.stats.PrivilegesRemoved++
	}
	if rs.opts.Progress != nil {
		rs.opts.Progress(dst, &rs.stats)
	}
	return id, nil
}

// verifyFile reads the restored file back in pieces of the stored chunks'
// lengths and compares their hashes and the total size. It does not depend
// on the repository's chunker, so it also works for copied snapshots.
func (rs *restorer) verifyFile(dir *fsutil.Dir, name string, n *repo.Node) error {
	f, err := dir.Root().Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	var size uint64
	for i, id := range n.Content {
		l, ok := rs.r.BlobLength(id)
		if !ok {
			return fmt.Errorf("chunk %d not in index", i)
		}
		if cap(rs.buf) < l {
			rs.buf = make([]byte, l)
		}
		b := rs.buf[:l]
		if _, err := io.ReadFull(f, b); err != nil {
			return fmt.Errorf("content differs at chunk %d: %w", i, err)
		}
		if repo.Hash(b) != id {
			return fmt.Errorf("content differs at chunk %d", i)
		}
		size += uint64(l) // #nosec G115 -- file sizes and counts are not negative
	}
	if extra, _ := f.Read(make([]byte, 1)); extra > 0 || size != n.Size {
		return fmt.Errorf("size differs (%d bytes restored, %d expected)", size, n.Size)
	}
	return nil
}

var zeroBlock [64 << 10]byte

func allZero(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	for len(b) > 0 {
		n := min(len(b), len(zeroBlock))
		if !bytes.Equal(b[:n], zeroBlock[:n]) {
			return false
		}
		b = b[n:]
	}
	return true
}
