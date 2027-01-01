package restorer

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"

	"github.com/max-zit/backupzit/internal/fsutil"
	"github.com/max-zit/backupzit/internal/repo"
)

// entry is a node of a tree as the restore handles it.
type entry struct {
	n *repo.Node
	// skip, if set, is reported for skipPath in the entry's place; nothing
	// is restored.
	skip     error
	skipPath string
	// ignore: neither the entry nor anything below it is selected.
	ignore   bool
	selected bool
	// name, if set, is the name the entry is written under instead of its
	// own (Options.SafeNames).
	name string
}

// diskName is the name the entry has on disk.
func (e *entry) diskName() string {
	if e.name != "" {
		return e.name
	}
	return e.n.Name
}

// entries decides for each node of t (in the folder dir of prefix) whether
// and where it is restored, before anything is written, so that the data of
// the files after the current one can be read ahead.
func (rs *restorer) entries(t *repo.Tree, prefix []string, dir *fsutil.Dir) []entry {
	// A folder never holds two restored entries of one name. A tampered
	// snapshot could pair a symlink with a folder of the same name, so that
	// the folder's files are written where the link points: skip duplicates.
	// Only entries that are restored count (#166: a Linux folder holding
	// Mail and mail failed the restore of another file of it on Windows).
	seen := make(map[string]bool)
	var names map[string]bool
	if runtime.GOOS == "windows" && len(rs.include) > 0 {
		// The include paths match case-insensitively on Windows, but a
		// name that the folder holds exactly as given picks only that
		// entry, not its twins in another case (#166).
		names = make(map[string]bool, len(t.Nodes))
		for i := range t.Nodes {
			names[t.Nodes[i].Name] = true
		}
	}
	out := make([]entry, len(t.Nodes))
	for i := range t.Nodes {
		n := &t.Nodes[i]
		e := &out[i]
		e.n = n
		if !validName(n.Name) {
			e.skip, e.skipPath = errors.New("invalid name in snapshot, skipped"), strings.Join(prefix, "/")+"/"+n.Name
			continue
		}
		if rs.opts.Leave != nil && rs.opts.Leave(n) {
			e.ignore = true
			continue
		}
		// The path and destination are built again when the entry is
		// restored: kept for all entries of a large folder, they would
		// take a lot of memory.
		comps := append(prefix[:len(prefix):len(prefix)], n.Name)
		var descend bool
		e.selected, descend = rs.match(comps, names)
		rs.noteMet(comps, names)
		if !e.selected && !descend {
			e.ignore = true
			continue
		}
		// A name Windows cannot hold (#180: dpkg's libtheoraenc1:amd64.shlibs
		// in a Linux backup) is reported as such, not left to fail as a
		// path that escapes its folder; a restore test writes it under a
		// safe name and still verifies its content.
		if checkWinNames && !rs.winSource {
			if why := winNameProblem(n.Name); why != "" {
				if !rs.opts.SafeNames {
					e.skip, e.skipPath = fmt.Errorf("name not allowed on Windows: %q (%s), skipped", n.Name, why), rs.dest(comps)
					continue
				}
				e.name = safeName(n.Name)
			}
		}
		key := e.diskName()
		if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
			key = strings.ToLower(key) // case-insensitive file systems
		}
		if seen[key] {
			e.skip, e.skipPath = errors.New("duplicate name in snapshot, skipped"), strings.Join(prefix, "/")+"/"+n.Name
			continue
		}
		seen[key] = true
		if rs.dir && len(prefix) == 0 && n.Name == ".zfs" {
			// The snapshot folder of a ZFS file system: writing there would
			// create or remove ZFS snapshots, never files.
			e.skip, e.skipPath = errors.New("ZFS snapshot folder in the backup, skipped"), n.Name
			continue
		}
		if rs.opts.SkipAgentConfig && (!rs.dir || rs.opts.Into != nil) && n.Type != repo.NodeDir && fsutil.IsAgentConfigPath(slices.Concat(rs.opts.From, comps)) {
			e.skip, e.skipPath = errors.New("configuration of a BackupZit agent (holds its secret), not restored"), rs.dest(comps)
			continue
		}
		if n.Type != repo.NodeDir && dir == nil {
			e.skip, e.skipPath = errors.New("not inside a folder, skipped"), rs.dest(comps)
		}
	}
	return out
}

// fileRun reads the chunks of the files between two folders of a tree in
// one ReadAhead, in the order they are written: while one file is written,
// the chunks of the next files are read (with many small files, each one
// waited for its own read before). It holds as many chunks and reads
// as the ReadAhead of one file did, and only one run of a restore reads at a
// time: a folder ends the run before its own files are restored.
type fileRun struct {
	ra    *repo.ReadAhead
	first map[int]int // entry -> index of its first chunk in the run
	end   int         // first entry after the run
}

// maxRunChunks bounds the plan of a run (the chunk IDs of its files) in a
// folder of very many files; the next run starts where it ends.
var maxRunChunks = 4096

// newRun plans the run of files from entry i to the next folder that is
// restored. Files that will be hard links to a file restored before are
// not read ahead; if the link fails, the copy reads its chunks itself.
func (rs *restorer) newRun(ctx context.Context, entries []entry, i int) *fileRun {
	run := &fileRun{first: map[int]int{}, end: len(entries)}
	var ids []repo.ID
	var want []bool
	links := map[string]bool{}
	for k := i; k < len(entries); k++ {
		e := &entries[k]
		if e.skip != nil || e.ignore {
			continue
		}
		if e.n.Type == repo.NodeDir {
			run.end = k
			break
		}
		if e.n.Type != repo.NodeFile || !e.selected || len(e.n.Content) == 0 {
			continue
		}
		read := true
		if u := e.n.Unix; u != nil && u.LinkKey != "" {
			_, linked := rs.links[u.LinkKey]
			read = !linked && !links[u.LinkKey]
			links[u.LinkKey] = true
		}
		run.first[k] = len(ids)
		ids = append(ids, e.n.Content...)
		for range e.n.Content {
			want = append(want, read)
		}
		if len(ids) >= maxRunChunks {
			run.end = k + 1
			break
		}
	}
	if len(ids) > 1 {
		run.ra = rs.r.ReadAhead(ctx, ids, func(i int) bool { return want[i] })
	}
	return run
}

// loader returns how the file of entry i reads its chunks, or nil if the
// run does not read them (the file reads them itself).
func (run *fileRun) loader(i int) func(int) ([]byte, error) {
	if run == nil || run.ra == nil {
		return nil
	}
	off, ok := run.first[i]
	if !ok {
		return nil
	}
	return func(k int) ([]byte, error) { return run.ra.Get(off + k) }
}

// close stops the reads of the run still in flight and waits for them.
func (run *fileRun) close() {
	if run != nil && run.ra != nil {
		run.ra.Close()
		run.ra = nil
	}
}
