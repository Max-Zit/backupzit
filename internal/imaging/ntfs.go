package imaging

import (
	"container/list"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/max-zit/backupzit/internal/fsutil"
	"github.com/max-zit/backupzit/internal/repo"
	ntfs "www.velocidex.com/golang/go-ntfs/parser"
)

// PartitionReader exposes a partition image as an io.ReaderAt. Blocks are
// loaded from the repository on demand and cached; unused blocks read as
// zeros.
type PartitionReader struct {
	ctx  context.Context
	r    *repo.Repository
	p    *repo.PartitionImage
	ids  []repo.ID
	size int64

	mu    sync.Mutex
	cache map[uint64]*list.Element
	lru   *list.List
	max   int
}

type cachedBlock struct {
	idx  uint64
	data []byte
}

// NewPartitionReader opens the block map of an included partition.
func NewPartitionReader(ctx context.Context, r *repo.Repository, p *repo.PartitionImage) (*PartitionReader, error) {
	if !p.Included {
		return nil, fmt.Errorf("partition %d was not included in the backup", p.Number)
	}
	ids, err := r.LoadBlockMap(ctx, p)
	if err != nil {
		return nil, err
	}
	return &PartitionReader{ctx: ctx, r: r, p: p, ids: ids, size: int64(p.Length), // #nosec G115 -- disk offsets, sizes and partition numbers are within range
		cache: map[uint64]*list.Element{}, lru: list.New(), max: 64}, nil
}

// Size is the partition length in bytes.
func (pr *PartitionReader) Size() int64 { return pr.size }

func (pr *PartitionReader) block(idx uint64) ([]byte, error) {
	pr.mu.Lock()
	if e, ok := pr.cache[idx]; ok {
		pr.lru.MoveToFront(e)
		data := e.Value.(*cachedBlock).data
		pr.mu.Unlock()
		return data, nil
	}
	pr.mu.Unlock()

	id := pr.ids[idx]
	var data []byte
	if !id.IsNull() {
		var err error
		data, err = pr.r.LoadBlob(pr.ctx, repo.DataBlob, id)
		if err != nil {
			return nil, fmt.Errorf("block %d: %w", idx, err)
		}
	}
	pr.mu.Lock()
	defer pr.mu.Unlock()
	pr.cache[idx] = pr.lru.PushFront(&cachedBlock{idx: idx, data: data})
	for pr.lru.Len() > pr.max {
		old := pr.lru.Back()
		pr.lru.Remove(old)
		delete(pr.cache, old.Value.(*cachedBlock).idx)
	}
	return data, nil
}

// ReadAt implements io.ReaderAt.
func (pr *PartitionReader) ReadAt(b []byte, off int64) (int, error) {
	if off >= pr.size {
		return 0, io.EOF
	}
	bs := int64(pr.p.BlockSize)
	n := 0
	for n < len(b) && off < pr.size {
		idx := uint64(off / bs) // #nosec G115 -- disk offsets, sizes and partition numbers are within range
		inner := off % bs
		data, err := pr.block(idx)
		if err != nil {
			return n, err
		}
		want := min(int64(len(b)-n), bs-inner, pr.size-off)
		if data == nil { // unused block
			clear(b[n : n+int(want)])
		} else {
			avail := int64(len(data)) - inner
			if avail < want {
				clear(b[n+int(max(avail, 0)) : n+int(want)])
				want2 := max(avail, 0)
				copy(b[n:], data[inner:inner+want2])
			} else {
				copy(b[n:], data[inner:inner+want])
			}
		}
		n += int(want)
		off += want
	}
	if n < len(b) {
		return n, io.EOF
	}
	return n, nil
}

// guard turns a panic of the file system reader into an error. It parses data
// from backed up disks: a damaged or crafted volume must not end the agent or
// the console.
func guard(err *error) {
	if p := recover(); p != nil {
		*err = fmt.Errorf("damaged or unsupported file system data: %v", p)
	}
}

// Volume is a read-only NTFS file system inside a partition image.
type Volume struct {
	ctx    *ntfs.NTFSContext
	mu     sync.Mutex // go-ntfs contexts are not safe for concurrent use
	failed *readErrors
}

// readErrors remembers that the storage could not be read: go-ntfs takes some
// of these errors for the end of a list, and files would be missing without a
// word. It is used under the lock of the volume.
type readErrors struct {
	r   io.ReaderAt
	err error
}

func (e *readErrors) ReadAt(b []byte, off int64) (int, error) {
	n, err := e.r.ReadAt(b, off)
	if err != nil && !errors.Is(err, io.EOF) && e.err == nil {
		e.err = err
	}
	return n, err
}

// take returns the first error since the last call.
func (e *readErrors) take() error {
	err := e.err
	e.err = nil
	return err
}

// Entry is a directory entry inside an image.
type Entry struct {
	Name    string    `json:"name"`
	Path    string    `json:"path"` // `\Users\ana`
	IsDir   bool      `json:"is_dir"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"mtime"`
	// ID is the MFT record number (see Visited); 0 when unknown.
	ID uint64 `json:"-"`
	// Stream is the name of the alternate data stream the entry is (Name
	// and Path end in ":" + Stream); "" for a file's main data. Restores to
	// Windows rely on it to tell a stream from a ':' in a name (WindowsName).
	Stream string `json:"-"`
	// Attrs are the file's DOS attributes from $STANDARD_INFORMATION
	// (AttrReadOnly, AttrHidden, AttrSystem, ...); a stream has those of its
	// file. 0 when unknown.
	Attrs uint32 `json:"-"`
	// ReparseTag is the tag of the file's reparse point ($REPARSE_POINT):
	// TagSymlink, TagMountPoint or another kind; 0 for none.
	ReparseTag uint32 `json:"-"`
}

// DOS attributes of an Entry (Attrs), as Windows numbers them.
const (
	AttrReadOnly = 0x1
	AttrHidden   = 0x2
	AttrSystem   = 0x4
)

// Reparse tags of links (Entry.ReparseTag).
const (
	TagMountPoint = 0xA0000003 // a junction (or a volume mount point)
	TagSymlink    = 0xA000000C // a symbolic link to a file or folder
	TagLxSymlink  = 0xA000001D // a symbolic link made by WSL
)

// IsLink reports whether the entry is a symbolic link or a junction.
// Restores write it as an empty file or folder (its own data or index):
// the link itself is not restored, and nothing is written through it.
func (e Entry) IsLink() bool {
	return e.ReparseTag == TagSymlink || e.ReparseTag == TagMountPoint || e.ReparseTag == TagLxSymlink
}

// attrTypeReparsePoint is the attribute type of $REPARSE_POINT.
const attrTypeReparsePoint = 0xC0

// folderFile is what a listing takes from the MFT record of a file.
type folderFile struct {
	names      []string // in the folder listed, without short (DOS) names
	streams    []fileStream
	modTime    time.Time
	attrs, tag uint32
}

// fileStream is a data stream of a file: the main one ("") or a named one.
type fileStream struct {
	name  string
	size  int64
	isDir bool
}

// readFolderFile reads the record of a file with a name in the folder parent
// (its MFT record); nil when it has none there. The attributes are looked at
// once: a crafted file can have very many.
func readFolderFile(c *ntfs.NTFSContext, mft *ntfs.MFT_ENTRY, parent uint64) *folderFile {
	f := &folderFile{}
	if !mft.Flags().IsSet("ALLOCATED") {
		return nil // deleted
	}
	isDir := mft.Flags().IsSet("DIRECTORY")
	var info, longName, index bool
	var data []fileStream
	for _, attr := range mft.EnumerateAttributes(c) {
		switch attr.Type().Value {
		case ntfs.ATTR_TYPE_STANDARD_INFORMATION:
			if attr.IsResident() { // always, as Windows writes it
				si := c.Profile.STANDARD_INFORMATION(attr.Data(c), 0)
				f.attrs = uint32(si.Flags().Value) // #nosec G115 -- read from a 32 bit field
				f.modTime = si.File_altered_time().Time
				info = true
			}
		case ntfs.ATTR_TYPE_FILE_NAME:
			if !attr.IsResident() {
				continue
			}
			fn := c.Profile.FILE_NAME(attr.Data(c), 0)
			kind := fn.NameType().Name
			switch kind {
			case "POSIX", "Win32", "DOS+Win32":
				longName = true
			}
			if kind != "DOS" && fn.MftReference() == parent {
				f.names = append(f.names, fn.Name())
			}
		case ntfs.ATTR_TYPE_DATA:
			// A stream in several parts has its size in the first one.
			if !attr.IsResident() && attr.Runlist_vcn_start() != 0 {
				continue
			}
			name := attr.Name()
			if name == "$I30" {
				name = ""
			}
			data = append(data, fileStream{name: name, size: attr.DataSize(), isDir: isDir && name == ""})
		case ntfs.ATTR_TYPE_INDEX_ROOT, ntfs.ATTR_TYPE_INDEX_ALLOCATION:
			index = true
		case attrTypeReparsePoint:
			var b [4]byte
			if n, _ := attr.Data(c).ReadAt(b[:], 0); n == len(b) {
				f.tag = binary.LittleEndian.Uint32(b[:])
			}
		}
	}
	if !info || !longName || len(f.names) == 0 {
		return nil
	}
	if index {
		f.streams = append(f.streams, fileStream{isDir: isDir})
	}
	f.streams = append(f.streams, data...)
	if len(f.streams) == 0 {
		return nil
	}
	return f
}

// ErrNotNTFS is returned for partitions without an NTFS file system.
var ErrNotNTFS = errors.New("partition does not contain an NTFS file system")

// ErrBitLockerBrowse is returned for a partition or VM volume that is
// encrypted with BitLocker in the backup (#181): its files cannot be read.
var ErrBitLockerBrowse = errors.New("BitLocker-encrypted: files cannot be browsed — restore the whole VM or disk, or back up the files with an agent inside the machine")

// OpenVolume opens the NTFS file system of an included partition.
func OpenVolume(ctx context.Context, r *repo.Repository, p *repo.PartitionImage) (*Volume, error) {
	if !strings.EqualFold(p.FileSystem, "NTFS") {
		return nil, ErrNotNTFS
	}
	pr, err := NewPartitionReader(ctx, r, p)
	if err != nil {
		return nil, err
	}
	// Read raw, a BitLocker volume is its encrypted data (#181).
	if IsBitLockerRaw(pr) {
		return nil, ErrBitLockerBrowse
	}
	return OpenNTFS(pr)
}

// OpenNTFS opens an NTFS file system on any reader (e.g. a partition inside
// a virtual machine disk).
func OpenNTFS(pr io.ReaderAt) (v *Volume, err error) {
	defer guard(&err)
	failed := &readErrors{r: pr}
	paged, err := ntfs.NewPagedReader(failed, 1024*1024, 128)
	if err != nil {
		return nil, err
	}
	c, err := ntfs.GetNTFSContext(paged, 0)
	if rerr := failed.take(); rerr != nil {
		return nil, fmt.Errorf("read NTFS: %w", rerr)
	}
	if err != nil {
		return nil, fmt.Errorf("read NTFS: %w", err)
	}
	return &Volume{ctx: c, failed: failed}, nil
}

// CleanPath normalises a path inside the volume to `\a\b` form.
func CleanPath(p string) string {
	p = strings.ReplaceAll(p, "/", `\`)
	var parts []string
	for _, s := range strings.Split(p, `\`) {
		switch s {
		case "", ".":
		case "..":
			if len(parts) > 0 {
				parts = parts[:len(parts)-1]
			}
		default:
			parts = append(parts, s)
		}
	}
	return `\` + strings.Join(parts, `\`)
}

// rootRecord is the MFT record of the root folder.
const rootRecord = 5

func (v *Volume) open(p string) (*ntfs.MFT_ENTRY, error) {
	root, err := v.ctx.GetMFT(rootRecord)
	if err != nil {
		return nil, err
	}
	p = CleanPath(p)
	if p == `\` {
		return root, nil
	}
	e := root
	for _, name := range strings.Split(strings.TrimPrefix(p, `\`), `\`) {
		if e, err = v.child(e, name); err != nil {
			return nil, err
		}
	}
	return e, nil
}

var errFound = errors.New("found")

// child opens name, in any case, in the folder dir. Index blocks no longer in
// use may still name a deleted file whose record another file has now: only a
// file that has the name itself, in this folder, is taken.
func (v *Volume) child(dir *ntfs.MFT_ENTRY, name string) (*ntfs.MFT_ENTRY, error) {
	name, _, _ = strings.Cut(name, ":") // the stream
	parent := uint64(dir.Record_number())
	var found *ntfs.MFT_ENTRY
	err := dir.WalkDir(v.ctx, func(idx *ntfs.INDEX_RECORD_ENTRY) error {
		entry := idx.File().Name()
		if found != nil && entry != name || !strings.EqualFold(entry, name) {
			return nil
		}
		mft, err := v.ctx.GetMFT(int64(idx.MftReference())) // #nosec G115 -- MFT references are 48 bit
		if err != nil || !mft.Flags().IsSet("ALLOCATED") {  // a deleted file keeps its name
			return nil
		}
		for _, fn := range mft.FileName(v.ctx) {
			if fn.MftReference() == parent && fn.Name() == entry {
				found = mft
				if entry == name {
					return errFound
				}
				return nil
			}
		}
		return nil
	})
	if found != nil && (err == nil || errors.Is(err, errFound)) {
		return found, nil
	}
	if err != nil {
		return nil, err
	}
	return nil, errors.New("not found")
}

// ErrContentElsewhere: the file is there, but its contents are not in its data.
// Read as they are, they would be zeros or ciphertext of the right size.
var ErrContentElsewhere = errors.New("its contents cannot be read from the disk image")

// contentElsewhere tells why the data of a file is not its contents, nil when it
// is. Named streams have their data, whatever the file is.
func contentElsewhere(c *ntfs.NTFSContext, mft *ntfs.MFT_ENTRY, stream string) error {
	why := func(s string) error {
		return fmt.Errorf("%w: %s; restore the whole disk or VM to get it", ErrContentElsewhere, s)
	}
	var tag, attrs uint32
	for _, attr := range mft.EnumerateAttributes(c) {
		switch attr.Type().Value {
		case ntfs.ATTR_TYPE_STANDARD_INFORMATION:
			if attr.IsResident() {
				attrs = uint32(c.Profile.STANDARD_INFORMATION(attr.Data(c), 0).Flags().Value) // #nosec G115 -- read from a 32 bit field
			}
		case attrTypeReparsePoint:
			var b [4]byte
			if n, _ := attr.Data(c).ReadAt(b[:], 0); n == len(b) {
				tag = binary.LittleEndian.Uint32(b[:])
			}
		case ntfs.ATTR_TYPE_DATA:
			if uint64(*attr.Flags())&(1<<14) != 0 && strings.EqualFold(attr.Name(), stream) {
				return why("it is encrypted with EFS")
			}
		}
	}
	const offline, recallOnOpen, recallOnAccess = 0x1000, 0x40000, 0x400000
	switch {
	case stream != "":
	case tag == 0x80000013:
		return why("Windows Server deduplicated it")
	case tag == 0x80000017:
		return why("Windows compressed it (CompactOS)")
	case tag != 0 && attrs&(offline|recallOnOpen|recallOnAccess) != 0:
		return why("it is only in the cloud (OneDrive) or on other storage")
	}
	return nil
}

// maxFolderWork bounds the attributes and index entries looked at in one
// listing. A folder of a million files needs about ten million; a crafted one
// can make every file point at the same 256 KiB of attribute list.
var maxFolderWork int64 = 128 << 20 // a variable for tests

// maxFolderEntries bounds the entries of one folder (names and streams).
var maxFolderEntries = 4 << 20 // a variable for tests

// limited runs f, which reads the volume, with a bound on its work. The error
// of f may be nil although the reader gave up: that one comes first.
func (v *Volume) limited(ctx context.Context, f func() error) error {
	_ = v.failed.take()
	v.ctx.StartWork(ctx, maxFolderWork)
	err := f()
	werr := v.ctx.EndWork()
	rerr := v.failed.take()
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	if rerr != nil {
		return fmt.Errorf("read the backup: %w", rerr)
	}
	if werr != nil {
		return werr
	}
	return err
}

// List returns the entries of a directory, folders first. NTFS metadata
// files ($MFT, ...) are hidden. Every name of a file with hard links is an
// entry of its own, and every named data stream (alternate data stream) is
// listed as "name:stream".
func (v *Volume) List(dir string) ([]Entry, error) {
	return v.ListContext(context.Background(), dir)
}

// ListContext is List that ends with ctx.
func (v *Volume) ListContext(ctx context.Context, dir string) (out []Entry, err error) {
	defer guard(&err)
	v.mu.Lock()
	defer v.mu.Unlock()
	dir = CleanPath(dir)
	err = v.limited(ctx, func() error {
		e, err := v.open(dir)
		if err != nil {
			return err
		}
		out, err = v.list(e, dir)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	return out, nil
}

// list lists the folder e, whose path is dir.
func (v *Volume) list(e *ntfs.MFT_ENTRY, dir string) ([]Entry, error) {
	// The names come from the directory's index, not from ntfs.ListDir: it
	// lists each file once with one of its names (from any directory), so
	// further hard links were missing or showed a name of another folder.
	dirRef := uint64(e.Record_number())
	files := map[uint64]*folderFile{} // those with several names here
	kept := 0                         // names and streams in files
	seen := map[string]bool{}
	var out []Entry
	err := e.WalkDir(v.ctx, func(idx *ntfs.INDEX_RECORD_ENTRY) error {
		fn := idx.File()
		name := fn.Name()
		// A ':' (allowed in the POSIX name space) would make the path read
		// as a stream of another file: "a:b" is stream b of a (L-N15).
		if !SafeName(name) || strings.ContainsRune(name, ':') || fn.NameType().Name == "DOS" {
			return nil
		}
		if strings.HasPrefix(name, "$") && dir == `\` {
			return nil
		}
		key := strings.ToLower(name)
		if seen[key] {
			return nil
		}
		// Index blocks no longer in use may still hold entries of deleted
		// files: only names the file itself has in this directory count.
		ref := idx.MftReference()
		f := files[ref]
		if f == nil {
			mft, err := v.ctx.GetMFT(int64(ref)) // #nosec G115 -- MFT references are 48 bit
			if err != nil {
				return nil
			}
			f = readFolderFile(v.ctx, mft, dirRef)
		}
		if f == nil || !slices.Contains(f.names, name) {
			return nil
		}
		if len(f.names) > 1 && files[ref] == nil {
			files[ref] = f
			kept += len(f.names) + len(f.streams)
		}
		seen[key] = true
		p := dir + `\` + name
		if dir == `\` {
			p = `\` + name
		}
		streams := map[string]bool{}
		for _, st := range f.streams {
			suffix := ""
			if st.name != "" {
				suffix = ":" + st.name
			}
			// A stream name comes from the disk too: one with a slash,
			// backslash or NUL (a crafted volume) would leave the folder,
			// and one with a further ':' (":$DATA") would name the file's
			// main data on Windows.
			if streams[st.name] || !SafeName(name+suffix) || strings.ContainsRune(st.name, ':') {
				continue
			}
			streams[st.name] = true
			out = append(out, Entry{Name: name + suffix, Path: p + suffix, IsDir: st.isDir, Size: st.size, ModTime: f.modTime, ID: ref, Stream: st.name,
				Attrs: f.attrs, ReparseTag: f.tag})
			if len(out) > maxFolderEntries {
				break
			}
		}
		// Each name and stream kept in files is listed too, so files of a
		// real volume cannot reach twice the bound of the entries first.
		if len(out) > maxFolderEntries || kept > 3*maxFolderEntries {
			return fmt.Errorf("the folder has more than %d entries", maxFolderEntries)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsDir != out[j].IsDir {
			return out[i].IsDir
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out, nil
}

// StreamName returns the name of the alternate data stream a path inside
// the volume names (`\dir\file:stream`), "" for the file's main data.
func StreamName(p string) string {
	base := p[strings.LastIndexAny(p, `\/`)+1:]
	if i := strings.IndexByte(base, ':'); i >= 0 {
		return base[i+1:]
	}
	return ""
}

// openData opens the data of a file, or of its alternate data stream when
// the path ends in ":stream". (Opening the path alone gives the file:
// go-ntfs drops the stream part.)
func (v *Volume) openData(p string) (ntfs.RangeReaderAt, error) {
	mft, err := v.open(p)
	if err != nil {
		return nil, err
	}
	if err := contentElsewhere(v.ctx, mft, StreamName(p)); err != nil {
		return nil, err
	}
	stream := ntfs.WILDCARD_STREAM_NAME
	if s := StreamName(p); s != "" {
		stream = s
	}
	return ntfs.OpenStream(v.ctx, mft, ntfs.ATTR_TYPE_DATA, ntfs.WILDCARD_STREAM_ID, stream)
}

// Stat returns the entry for a path.
func (v *Volume) Stat(p string) (Entry, error) {
	return v.statContext(context.Background(), p)
}

func (v *Volume) statContext(ctx context.Context, p string) (Entry, error) {
	p = CleanPath(p)
	if p == `\` {
		return Entry{Name: `\`, Path: `\`, IsDir: true, ID: rootRecord}, nil
	}
	parent := CleanPath(p[:strings.LastIndex(p, `\`)])
	name := p[strings.LastIndex(p, `\`)+1:]
	entries, err := v.ListContext(ctx, parent)
	if err != nil {
		return Entry{}, err
	}
	for _, e := range entries {
		if strings.EqualFold(e.Name, name) {
			return e, nil
		}
	}
	return Entry{}, fmt.Errorf("%s: not found", p)
}

// RealPath returns p with every component as the volume lists it: its long
// name in its own case. go-ntfs also opens a folder by its short (8.3)
// name, so `\PROGRA~2\backupzit\agent.json` would read as the agent's
// configuration under another path; checks on a path (X2) are made on the
// one RealPath returns. A component that is not listed is an error.
func (v *Volume) RealPath(p string) (string, error) {
	return v.realPathContext(context.Background(), p)
}

func (v *Volume) realPathContext(ctx context.Context, p string) (string, error) {
	p = CleanPath(p)
	if p == `\` {
		return p, nil
	}
	cur := `\`
	for _, name := range strings.Split(strings.TrimPrefix(p, `\`), `\`) {
		entries, err := v.ListContext(ctx, cur)
		if err != nil {
			return "", err
		}
		found := ""
		for _, e := range entries {
			if strings.EqualFold(e.Name, name) {
				found = e.Path
				break
			}
		}
		if found == "" {
			return "", fmt.Errorf("%s: not found", p)
		}
		cur = found
	}
	return cur, nil
}

// agentConfigPath tells whether a path inside the volume is a
// configuration file of a BackupZit agent (a variable for tests).
var agentConfigPath = fsutil.IsAgentConfigVolumePath

// AgentConfigSkipped is how a file restore lists a configuration file of a
// BackupZit agent it left out (X2).
func AgentConfigSkipped(p string) string {
	return p + ": configuration of a BackupZit agent (holds its secret), not restored"
}

// ExtractStats summarises an extraction.
type ExtractStats struct {
	Files    uint64
	Dirs     uint64
	Bytes    uint64
	Duration time.Duration
	Errors   []string
}

// Extract copies paths (files or folders, recursively) out of the volume.
// Each path is written to dest(path), e.g. `D:\Restore\Users\ana\x.txt`.
// It is ExtractBelow without a restore folder (the original location).
func (v *Volume) Extract(ctx context.Context, paths []string, dest func(p string) string, progress func(*ExtractStats)) (*ExtractStats, error) {
	return v.ExtractBelow(ctx, paths, "", dest, progress)
}

// ExtractBelow is Extract into the restore folder root: every folder from
// root down is a real folder (a link or junction there is replaced, see
// MkdirBelow), so nothing is written outside root through a link. The
// configuration of a BackupZit agent (agent.json, X2) is left out and
// listed in the errors: a file restore never hands it out.
func (v *Volume) ExtractBelow(ctx context.Context, paths []string, root string, dest func(p string) string, progress func(*ExtractStats)) (*ExtractStats, error) {
	st := &ExtractStats{}
	tg, err := OpenTarget(root)
	if err != nil {
		return st, err
	}
	defer tg.Close() //nolint:errcheck // the folder handle
	start := time.Now()
	var seen Visited
	var links []string // symbolic links and junctions, written as empty files or folders
	// Files get their attributes once the streams that may follow them are
	// written: a read-only file refuses them.
	var top []Written // selected files, whose attributes are set last
	setAttrs := func(w Written) {
		if err := w.SetAttrs(tg); err != nil {
			st.Errors = append(st.Errors, fmt.Sprintf("%s: set the attributes: %v", w.Path, err))
		}
	}
	// walk restores e; a file it wrote is returned (ok) for its attributes.
	var walk func(e Entry, depth int) (w Written, ok bool, err error)
	walk = func(e Entry, depth int) (Written, bool, error) {
		if err := ctx.Err(); err != nil {
			return Written{}, false, err
		}
		if depth > MaxDepth {
			st.Errors = append(st.Errors, fmt.Sprintf("%s: more than %d folders deep (damaged file system?), skipped", e.Path, MaxDepth))
			return Written{}, false, nil
		}
		if runtime.GOOS == "windows" && !WindowsName(e.Path, e.Stream) {
			st.Errors = append(st.Errors, ColonMessage(e.Path))
			return Written{}, false, nil
		}
		target := dest(e.Path)
		if e.IsDir {
			if !seen.Enter(e.ID) {
				st.Errors = append(st.Errors, LoopMessage(e.Path))
				return Written{}, false, nil
			}
			if err := tg.Mkdir(target); err != nil {
				st.Errors = append(st.Errors, fmt.Sprintf("%s: %v", e.Path, err))
				return Written{}, false, nil
			}
			if e.IsLink() {
				links = append(links, e.Path)
			}
			children, err := v.ListContext(ctx, e.Path)
			if err != nil {
				if ctx.Err() != nil {
					return Written{}, false, ctx.Err()
				}
				st.Errors = append(st.Errors, fmt.Sprintf("%s: %v", e.Path, err))
				return Written{}, false, nil
			}
			var files []Written
			for _, c := range children {
				w, ok, err := walk(c, depth+1)
				if err != nil {
					return Written{}, false, err
				}
				if ok {
					files = append(files, w)
				}
			}
			for _, w := range files {
				setAttrs(w)
			}
			st.Dirs++
			if !e.ModTime.IsZero() {
				_ = tg.Chtimes(target, e.ModTime, e.ModTime)
			}
			setAttrs(Written{Path: e.Path, Target: target, Attrs: e.Attrs})
			return Written{}, false, nil
		}
		if agentConfigPath(e.Path) {
			st.Errors = append(st.Errors, AgentConfigSkipped(e.Path))
			return Written{}, false, nil
		}
		n, key, err := v.extractFile(ctx, e, tg, target)
		if err != nil {
			st.Errors = append(st.Errors, fmt.Sprintf("%s: %v", e.Path, err))
			return Written{}, false, nil
		}
		if e.IsLink() && e.Stream == "" {
			links = append(links, e.Path)
		}
		st.Files++
		st.Bytes += uint64(n) // #nosec G115 -- disk offsets, sizes and partition numbers are within range
		if progress != nil {
			progress(st)
		}
		if e.Stream != "" {
			return Written{}, false, nil // a stream has the attributes of its file
		}
		return Written{Path: e.Path, Target: target, Attrs: e.Attrs, Key: key}, true, nil
	}
	for _, p := range paths {
		// By the names the volume lists, so that a short name does not
		// pass the agent configuration check (X2).
		rp, err := v.realPathContext(ctx, p)
		if err != nil {
			if ctx.Err() != nil {
				return st, ctx.Err()
			}
			st.Errors = append(st.Errors, err.Error())
			continue
		}
		e, err := v.statContext(ctx, rp)
		if err != nil {
			if ctx.Err() != nil {
				return st, ctx.Err()
			}
			st.Errors = append(st.Errors, err.Error())
			continue
		}
		// Per selected path: one selected inside another is copied again,
		// as before, instead of being reported as a loop.
		seen = Visited{}
		w, ok, err := walk(e, 0)
		if err != nil {
			return st, err
		}
		if ok {
			top = append(top, w)
		}
	}
	// Selected files after all selected streams, which may be theirs.
	for _, w := range top {
		setAttrs(w)
	}
	if len(links) > 0 {
		st.Errors = append(st.Errors, LinksMessage(links))
	}
	st.Duration = time.Since(start)
	return st, nil
}

// extractFile writes the file or stream e to target and returns its size
// and, for a file with attributes to set later, its FileKey.
func (v *Volume) extractFile(ctx context.Context, e Entry, tg *Target, target string) (int64, FileKey, error) {
	data, err := v.openLocked(ctx, e.Path)
	if err != nil {
		return 0, FileKey{}, err
	}
	if err := tg.Mkdir(filepath.Dir(target)); err != nil {
		return 0, FileKey{}, err
	}
	tmp := TempTarget(target)
	// NTFS has no Unix permissions: only the owner may read restored
	// files on Linux (on Windows the target folder's ACL applies).
	f, err := tg.Create(tmp)
	if err != nil {
		return 0, FileKey{}, err
	}
	buf := make([]byte, 1<<20)
	var off int64
	for off < e.Size {
		want := min(int64(len(buf)), e.Size-off)
		n, rerr := lockedReaderAt{v, data}.ReadAt(buf[:want], off)
		if n > 0 {
			if _, err := f.Write(buf[:n]); err != nil {
				_ = f.Close()
				_ = tg.Remove(tmp)
				return 0, FileKey{}, err
			}
			off += int64(n)
		}
		if rerr != nil && rerr != io.EOF {
			_ = f.Close()
			_ = tg.Remove(tmp)
			return 0, FileKey{}, rerr
		}
		if n == 0 {
			break
		}
	}
	var key FileKey
	if tmp != target {
		if !e.ModTime.IsZero() {
			_ = fsutil.SetTimes(f, e.ModTime) // through the handle, before it gets its name
		}
		if perm := ReadOnlyPerm(0o600, e.Attrs); perm != 0o600 {
			_ = f.Chmod(perm) // read-only outside Windows, through the handle too
		}
		if e.Attrs&DOSAttrs != 0 {
			key = KeyOf(f)
		}
	}
	if err := f.Close(); err != nil {
		_ = tg.Remove(tmp)
		return 0, FileKey{}, err
	}
	if off != e.Size {
		_ = tg.Remove(tmp)
		return 0, FileKey{}, fmt.Errorf("read %d of %d bytes", off, e.Size)
	}
	if tmp == target {
		return off, FileKey{}, nil // a stream, written in place (its file has the time)
	}
	if err := tg.Replace(tmp, target); err != nil {
		_ = tg.Remove(tmp)
		return 0, FileKey{}, err
	}
	return off, key, nil
}

// TempTarget returns the file a restore writes before renaming it to
// target. Alternate data streams on Windows ("file:stream") are written in
// place: a stream cannot be renamed to another stream name.
func TempTarget(target string) string {
	if runtime.GOOS == "windows" && strings.Contains(filepath.Base(target), ":") {
		return target
	}
	// Not the file's name with a suffix: that name may already be as long as
	// the file system allows.
	return filepath.Join(filepath.Dir(target), fsutil.PartName())
}

// OpenSnapshotVolume opens the NTFS volume of a partition of sn; ref is a
// PartRef (the partition number for the first disk image).
func OpenSnapshotVolume(ctx context.Context, r *repo.Repository, sn *repo.Snapshot, ref int) (*repo.PartitionImage, *Volume, error) {
	img, part := SplitPartRef(ref)
	if len(sn.Images) == 0 {
		return nil, nil, fmt.Errorf("snapshot %s is not an image backup", sn.ID.Short())
	}
	if img < 0 || img >= len(sn.Images) {
		return nil, nil, fmt.Errorf("image has no disk %d", img)
	}
	for i := range sn.Images[img].Partitions {
		p := &sn.Images[img].Partitions[i]
		if p.Number == part {
			v, err := OpenVolume(ctx, r, p)
			return p, v, err
		}
	}
	return nil, nil, fmt.Errorf("image has no partition %d", part)
}

// DestFunc maps paths inside a partition to restore targets: below target,
// or to the partition's original drive when target is empty. Below a target
// the drive letter becomes the first folder (D:\Restore\C\Users\...), as
// with file backups; a partition without a drive letter keeps its paths.
func DestFunc(p *repo.PartitionImage, target string) (func(string) string, error) {
	if target == "" {
		if len(p.MountPoints) == 0 {
			return nil, fmt.Errorf("partition %d had no drive letter; choose a folder to restore into", p.Number)
		}
		root := p.MountPoints[0]
		return func(path string) string {
			return filepath.Join(root, filepath.FromSlash(strings.ReplaceAll(path, `\`, "/")))
		}, nil
	}
	base := target
	if len(p.MountPoints) > 0 {
		if m := p.MountPoints[0]; len(m) >= 2 && m[1] == ':' && unicode.IsLetter(rune(m[0])) {
			base = filepath.Join(target, strings.ToUpper(m[:1]))
		}
	}
	return func(path string) string {
		return filepath.Join(base, filepath.FromSlash(strings.ReplaceAll(path, `\`, "/")))
	}, nil
}

// ReadFile returns a reader for the contents of a file.
func (v *Volume) ReadFile(p string) (io.Reader, int64, error) {
	e, err := v.Stat(p)
	if err != nil {
		return nil, 0, err
	}
	if e.IsDir {
		return nil, 0, fmt.Errorf("%s is a folder", p)
	}
	data, err := v.openLocked(context.Background(), e.Path)
	if err != nil {
		return nil, 0, err
	}
	return io.NewSectionReader(lockedReaderAt{v, data}, 0, e.Size), e.Size, nil
}

// openLocked is openData for callers that do not hold the lock.
func (v *Volume) openLocked(ctx context.Context, p string) (r io.ReaderAt, err error) {
	defer guard(&err)
	v.mu.Lock()
	defer v.mu.Unlock()
	err = v.limited(ctx, func() (err error) {
		r, err = v.openData(p)
		return err
	})
	if err != nil {
		return nil, err
	}
	return r, nil
}

type lockedReaderAt struct {
	v *Volume
	r io.ReaderAt
}

func (l lockedReaderAt) ReadAt(b []byte, off int64) (n int, err error) {
	defer guard(&err)
	l.v.mu.Lock()
	defer l.v.mu.Unlock() // also when go-ntfs panics
	_ = l.v.failed.take()
	n, err = l.r.ReadAt(b, off)
	if rerr := l.v.failed.take(); rerr != nil {
		err = rerr
	}
	return n, err
}

// SafeName tells whether a name read from a guest file system can be used
// as one path element: not empty, not "." or "..", no slash, backslash or
// NUL. A crafted directory entry could otherwise point a restore outside
// its folder (on Windows a backslash separates folders) or loop forever.
func SafeName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\\\x00")
}

// WindowsName tells whether a path inside a backed up file system (folders
// separated by "/" or "\") can be restored below a Windows folder. Windows
// reads a ':' as the start of a stream name: a Linux file "a:b" would be
// written into stream b of the file a, and "a::$DATA" over a itself. SafeName
// allows ':', which is an ordinary character on Linux; on Windows only an
// NTFS alternate data stream, whose name is carried apart (Entry.Stream),
// may end the path in ":stream" (L-N15).
func WindowsName(p, stream string) bool {
	if stream != "" {
		base, ok := strings.CutSuffix(p, ":"+stream)
		if !ok || strings.ContainsRune(stream, ':') || base == "" || strings.HasSuffix(base, "/") || strings.HasSuffix(base, `\`) {
			return false
		}
		p = base
	}
	return !strings.ContainsRune(p, ':')
}

// ColonMessage is how a restore to Windows reports a path WindowsName
// refuses.
func ColonMessage(p string) string {
	return p + ": Windows does not allow ':' in file names (it would write into a stream of another file), skipped"
}

// MaxDepth limits how deep restores, downloads and listings walk into a
// file system read from a backup: a crafted one may nest folders without end.
const MaxDepth = 256

// Visited remembers the folders a walk has entered, by their MFT record or
// inode number. In a damaged or crafted file system a folder can contain
// itself or be reachable under several names: two entries pointing back to
// their own folder already make 2^MaxDepth paths, and a restore would create
// folders until it is cancelled.
type Visited map[uint64]bool

// Enter reports whether the folder with the given id may be walked: false
// when this walk entered it before. An unknown id (0) is always walked;
// MaxDepth still bounds those.
func (v Visited) Enter(id uint64) bool {
	if id == 0 {
		return true
	}
	if v[id] {
		return false
	}
	v[id] = true
	return true
}

// LoopMessage is how a walk reports a folder it entered before.
func LoopMessage(p string) string {
	return p + ": the same folder as one already copied (a loop in a damaged file system?), skipped"
}
