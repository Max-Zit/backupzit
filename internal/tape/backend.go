package tape

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
)

// A tape set is a repository of its own (config and keys made when the set
// starts, with the copy job's key). Its packs of file data are on tape
// only; everything else (config, keys, index files, snapshots and the packs
// of folder lists and block maps) is in the set's mirror on the agent and
// on tape too, written at the end of each session.
//
// Mirror layout below the tape folder (backend.Options.TapeMirrorDir):
//
//	<set id>/repo/          the mirror (a local repository folder)
//	<set id>/set.json       SetState: the set's tapes and sessions
//	<set id>/catalog/N.json the catalog of session N
//	media.json              MediaState: labels seen, by barcode
//
// A restore stages the data packs it needs in <set id>/staging-<run>/.

// DefaultMirrorDir is where tape set mirrors live by default. It is the
// agent's own folder: /var/lib/backupzit belongs to the console's service
// user when the console runs on the same computer (#124), and the agent
// refuses a tape folder below a folder that another user owns.
const DefaultMirrorDir = "/var/lib/backupzit-agent/tape"

// LegacyMirrorDir is the default of the first LTO builds. A computer whose
// tape sets are there keeps using it.
const LegacyMirrorDir = "/var/lib/backupzit/tape"

// DefaultRoot is the tape folder used when the target sets none: the
// legacy folder when it holds the tape catalog (media.json) and only root
// can change it, else DefaultMirrorDir. A catalog that another user put
// there does not make the agent use (and then refuse) that folder.
func DefaultRoot() string {
	if fi, err := os.Lstat(filepath.Join(LegacyMirrorDir, "media.json")); err == nil && fi.Mode().IsRegular() && CheckMirrorRoot(LegacyMirrorDir) == nil {
		return LegacyMirrorDir
	}
	return DefaultMirrorDir
}

// DefaultTapePackSize is the pack size of new tape sets: larger packs keep
// a drive streaming and the catalog short.
const DefaultTapePackSize = 64 << 20

// ErrOnTape: the object is on tape only (a data pack of a tape set).
var ErrOnTape = errors.New("on tape only")

// SetState is what the agent keeps of a tape set (set.json).
type SetState struct {
	SetID     string     `json:"set_id"`
	Pool      string     `json:"pool,omitempty"`
	BlockSize int        `json:"block_size"`
	Created   time.Time  `json:"created"`
	Sessions  int        `json:"sessions"`
	Tapes     []TapeInfo `json:"tapes"`
	// Drive is the drive device of the storage target that writes the set
	// (PruneMirrors removes only mirrors of its own target).
	Drive string `json:"drive,omitempty"`
}

func setDir(root, setID string) (string, error) {
	if !ValidUUID(setID) {
		return "", fmt.Errorf("bad tape set ID %q", setID)
	}
	if root == "" {
		root = DefaultRoot()
	}
	return filepath.Join(root, setID), nil
}

func (s *SetState) validate() error {
	if !ValidUUID(s.SetID) || !ValidPool(s.Pool) || !ValidBlockSize(s.BlockSize) || s.Sessions < 0 || s.Sessions > maxSession || len(s.Tapes) > maxSeq {
		return errors.New("tape set state: bad content")
	}
	for i, t := range s.Tapes {
		if t.Seq != i+1 || !ValidUUID(t.UUID) || !ValidBarcode(t.Barcode) || t.NextFile < 0 || t.NextFile > maxFile {
			return errors.New("tape set state: bad tape list")
		}
	}
	return nil
}

// readSmall reads a file of at most limit bytes.
func readSmall(path string, limit int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|noFollow, 0) // #nosec G304 -- below the agent's tape folder, names checked; no links followed
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s is too large", path)
	}
	return b, nil
}

// writeFileAtomic writes a file through a temporary one and a rename.
func writeFileAtomic(path string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(b)
	serr := tmp.Sync()
	cerr := tmp.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return nil
}

// LoadSetState reads a set's state; os.ErrNotExist when the agent has no
// mirror of the set.
func LoadSetState(root, setID string) (*SetState, error) {
	dir, err := setDir(root, setID)
	if err != nil {
		return nil, err
	}
	b, err := readSmall(filepath.Join(dir, "set.json"), 64<<20)
	if err != nil {
		return nil, err
	}
	var s SetState
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("tape set state: %w", err)
	}
	if s.SetID != setID {
		return nil, errors.New("tape set state of another set")
	}
	return &s, s.validate()
}

// Save writes the set's state.
func (s *SetState) Save(root string) error {
	if err := s.validate(); err != nil {
		return err
	}
	dir, err := setDir(root, s.SetID)
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(dir, "set.json"), b)
}

// mergeTapes adds what a writer did on its tapes.
func (s *SetState) mergeTapes(used []TapeInfo) {
	for _, t := range used {
		if t.Seq >= 1 && t.Seq <= len(s.Tapes) {
			old := &s.Tapes[t.Seq-1]
			old.Bytes += t.Bytes
			old.Full = old.Full || t.Full
			old.NextFile = t.NextFile
			if t.UUID != "" {
				old.UUID, old.Barcode = t.UUID, t.Barcode
			}
		} else if t.Seq == len(s.Tapes)+1 {
			s.Tapes = append(s.Tapes, t)
		}
	}
}

var catalogFile = regexp.MustCompile(`^[0-9]{6}\.json$`)

func saveCatalog(root string, c *Catalog) error {
	dir, err := setDir(root, c.SetID)
	if err != nil {
		return err
	}
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(dir, "catalog", fmt.Sprintf("%06d.json", c.Session)), b)
}

// LoadCatalogs reads the catalogs of a set's sessions, oldest first.
func LoadCatalogs(root, setID string) ([]*Catalog, error) {
	dir, err := setDir(root, setID)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(filepath.Join(dir, "catalog"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []*Catalog
	for _, e := range entries {
		if !e.Type().IsRegular() || !catalogFile.MatchString(e.Name()) {
			continue
		}
		b, err := readSmall(filepath.Join(dir, "catalog", e.Name()), MaxObjectSize)
		if err != nil {
			return nil, err
		}
		c, err := DecodeCatalog(b)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name(), err)
		}
		if c.SetID != setID {
			return nil, fmt.Errorf("%s: catalog of another set", e.Name())
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Session < out[j].Session })
	return out, nil
}

// MediaState is what the agent remembers of tapes (media.json).
type MediaState struct {
	Known     map[string]KnownTape `json:"known"`
	Abandoned []string             `json:"abandoned_sets,omitempty"`
}

// LoadMediaState reads media.json (empty when there is none).
func LoadMediaState(root string) *MediaState {
	if root == "" {
		root = DefaultRoot()
	}
	m := &MediaState{Known: map[string]KnownTape{}}
	b, err := readSmall(filepath.Join(root, "media.json"), 16<<20)
	if err != nil || json.Unmarshal(b, m) != nil {
		return &MediaState{Known: map[string]KnownTape{}}
	}
	if m.Known == nil {
		m.Known = map[string]KnownTape{}
	}
	for bc := range m.Known {
		if !ValidBarcode(bc) || bc == "" {
			delete(m.Known, bc)
		}
	}
	m.Abandoned = slices.DeleteFunc(m.Abandoned, func(s string) bool { return !ValidUUID(s) })
	return m
}

// Save writes media.json.
func (m *MediaState) Save(root string) error {
	if root == "" {
		root = DefaultRoot()
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(root, "media.json"), b)
}

// AbandonedMap returns the abandoned sets as a set.
func (m *MediaState) AbandonedMap() map[string]bool {
	out := map[string]bool{}
	for _, s := range m.Abandoned {
		out[s] = true
	}
	return out
}

// WriteBackend is the storage of a tape set during a copy session: data
// packs stream to tape, everything else goes to the mirror (and to tape
// at the end of the session, Finish).
type WriteBackend struct {
	mirror *backend.Local
	setID  string

	mu      sync.Mutex
	w       *Writer
	onTape  map[string]int64 // data packs on tape: name -> size
	queued  []string         // mirror objects for the tape at the end
	queuedM map[string]bool
	sp      *spool // writes the packs to tape in bursts (started by the first pack)
	buffer  BufferOptions
	bufNote string
	written []string // mirror objects saved this session
	err     error
	done    bool
}

// NewWriteBackend returns the storage of set setID with its mirror at
// mirrorDir, writing through w. onTape are the data packs earlier sessions
// put on tape (from the catalogs).
func NewWriteBackend(mirrorDir, setID string, w *Writer, onTape map[string]int64) (*WriteBackend, error) {
	m, err := backend.OpenLocal(mirrorDir)
	if err != nil {
		return nil, err
	}
	if onTape == nil {
		onTape = map[string]int64{}
	}
	return &WriteBackend{mirror: m, setID: setID, w: w, onTape: onTape, queuedM: map[string]bool{}}, nil
}

// BufferNote says why the buffer folder was not used as asked ("": it was,
// or none was asked for), after Finish.
func (b *WriteBackend) BufferNote() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.bufNote
}

func isPack(name string) bool { return strings.HasPrefix(name, "data/") }
func isLock(name string) bool { return strings.HasPrefix(name, "locks/") }

// SavePack writes a pack to tape; one with folder lists or block maps is
// kept in the mirror too.
func (b *WriteBackend) SavePack(ctx context.Context, name string, data []byte, hasTrees bool) error {
	if !ValidObjectName(name) || !isPack(name) {
		return fmt.Errorf("tape set: %q is not a pack name", name)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil {
		return b.err
	}
	if b.done {
		return errors.New("tape set: session finished")
	}
	if _, ok := b.onTape[name]; !ok {
		if b.sp == nil {
			b.sp = newSpool(ctx, b.w, b.buffer)
		}
		if err := b.sp.add(ctx, name, data); err != nil {
			b.err = fmt.Errorf("tape: %w", err)
			return b.err
		}
		b.onTape[name] = int64(len(data))
	}
	if hasTrees {
		if err := b.mirror.Save(ctx, name, data); err != nil {
			return err
		}
		b.written = append(b.written, name)
	}
	return nil
}

func (b *WriteBackend) Save(ctx context.Context, name string, data []byte) error {
	switch {
	case isLock(name):
		return b.mirror.Save(ctx, name, data)
	case isPack(name):
		return b.SavePack(ctx, name, data, false)
	case !ValidObjectName(name):
		return fmt.Errorf("tape set: %q is not stored", name)
	}
	if err := b.mirror.Save(ctx, name, data); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.written = append(b.written, name)
	if !b.queuedM[name] {
		b.queuedM[name] = true
		b.queued = append(b.queued, name)
	}
	return nil
}

func (b *WriteBackend) tapeOnly(ctx context.Context, name string, err error) error {
	if errors.Is(err, backend.ErrNotFound) && isPack(name) {
		b.mu.Lock()
		_, ok := b.onTape[name]
		b.mu.Unlock()
		if ok {
			return fmt.Errorf("%s: %w", name, ErrOnTape)
		}
	}
	return err
}

func (b *WriteBackend) Load(ctx context.Context, name string) ([]byte, error) {
	d, err := b.mirror.Load(ctx, name)
	return d, b.tapeOnly(ctx, name, err)
}

func (b *WriteBackend) LoadRange(ctx context.Context, name string, offset int64, length int) ([]byte, error) {
	d, err := b.mirror.LoadRange(ctx, name, offset, length)
	return d, b.tapeOnly(ctx, name, err)
}

func (b *WriteBackend) Size(ctx context.Context, name string) (int64, error) {
	n, err := b.mirror.Size(ctx, name)
	if errors.Is(err, backend.ErrNotFound) && isPack(name) {
		b.mu.Lock()
		size, ok := b.onTape[name]
		b.mu.Unlock()
		if ok {
			return size, nil
		}
	}
	return n, err
}

func (b *WriteBackend) List(ctx context.Context, dir string) ([]string, error) {
	names, err := b.mirror.List(ctx, dir)
	if err != nil && !errors.Is(err, backend.ErrNotFound) {
		return nil, err
	}
	if dir == "data" || strings.HasPrefix(dir, "data/") {
		have := map[string]bool{}
		for _, n := range names {
			have[n] = true
		}
		b.mu.Lock()
		for n := range b.onTape {
			if !have[n] && strings.HasPrefix(n, dir+"/") {
				names = append(names, n)
			}
		}
		b.mu.Unlock()
		sort.Strings(names)
	}
	return names, nil
}

func (b *WriteBackend) Remove(ctx context.Context, name string) error {
	if isLock(name) {
		return b.mirror.Remove(ctx, name)
	}
	return fmt.Errorf("tape set: %s is not removed (tape sets are recycled as a whole): %w", name, backend.ErrReadOnly)
}

func (b *WriteBackend) Location() string { return "tape set " + b.setID }
func (b *WriteBackend) Close() error     { return b.mirror.Close() }

// Finish writes the session's mirror objects to tape, then the trailer,
// and returns the catalog and the tapes used.
func (b *WriteBackend) Finish(ctx context.Context) (*Catalog, []TapeInfo, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil {
		return nil, nil, b.err
	}
	if b.sp != nil {
		// The packs that wait in the spool go to tape before the mirror
		// objects that name them.
		err := b.sp.drain()
		b.bufNote = b.sp.note
		b.sp = nil
		if err != nil {
			b.err = fmt.Errorf("tape: %w", err)
			return nil, nil, b.err
		}
	}
	// The config and keys first: a rebuild from tape reads them first.
	names := slices.Clone(b.queued)
	rank := func(n string) int {
		switch {
		case n == "config":
			return 0
		case strings.HasPrefix(n, "keys/"):
			return 1
		case strings.HasPrefix(n, "index/"):
			return 2
		}
		return 3
	}
	sort.SliceStable(names, func(i, j int) bool { return rank(names[i]) < rank(names[j]) })
	for _, n := range names {
		data, err := b.mirror.Load(ctx, n)
		if errors.Is(err, backend.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if err := b.w.WriteObject(ctx, n, data); err != nil {
			b.err = err
			return nil, nil, fmt.Errorf("tape: %w", err)
		}
	}
	cat, tapes, err := b.w.Finish(ctx)
	if err != nil {
		b.err = err
		return nil, nil, fmt.Errorf("tape: %w", err)
	}
	b.done = true
	return cat, tapes, nil
}

// Abort ends a failed session: the tape session is closed without a
// trailer and what the session saved in the mirror is removed again, so
// the mirror names nothing that is not on tape. It returns the tapes used.
func (b *WriteBackend) Abort(ctx context.Context) []TapeInfo {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.done {
		if b.sp != nil {
			b.sp.stop()
			b.sp = nil
		}
		b.w.Abort()
		b.done = true
		for _, n := range b.written {
			_ = b.mirror.Remove(ctx, n)
		}
	}
	return b.w.Tapes()
}

// Overlay is the storage a restore from tape reads: data packs staged from
// tape in front of the set's mirror. Locks go to the staging folder;
// nothing else is written.
type Overlay struct {
	Mirror, Staging backend.Backend
}

func (o *Overlay) Save(ctx context.Context, name string, data []byte) error {
	if isLock(name) {
		return o.Staging.Save(ctx, name, data)
	}
	return backend.ErrReadOnly
}

func (o *Overlay) pick(ctx context.Context, name string) backend.Backend {
	if isLock(name) {
		return o.Staging
	}
	if isPack(name) {
		if _, err := o.Staging.Size(ctx, name); err == nil {
			return o.Staging
		}
	}
	return o.Mirror
}

func (o *Overlay) Load(ctx context.Context, name string) ([]byte, error) {
	b, err := o.pick(ctx, name).Load(ctx, name)
	if errors.Is(err, backend.ErrNotFound) && isPack(name) {
		err = fmt.Errorf("%s was not read from tape: %w", name, err)
	}
	return b, err
}

func (o *Overlay) LoadRange(ctx context.Context, name string, offset int64, length int) ([]byte, error) {
	return o.pick(ctx, name).LoadRange(ctx, name, offset, length)
}

func (o *Overlay) Size(ctx context.Context, name string) (int64, error) {
	return o.pick(ctx, name).Size(ctx, name)
}

func (o *Overlay) List(ctx context.Context, dir string) ([]string, error) {
	if dir == "locks" || strings.HasPrefix(dir, "locks/") {
		return o.Staging.List(ctx, dir)
	}
	names, err := o.Mirror.List(ctx, dir)
	if err != nil && !errors.Is(err, backend.ErrNotFound) {
		return nil, err
	}
	if dir == "data" || strings.HasPrefix(dir, "data/") {
		staged, err := o.Staging.List(ctx, dir)
		if err != nil && !errors.Is(err, backend.ErrNotFound) {
			return nil, err
		}
		have := map[string]bool{}
		for _, n := range names {
			have[n] = true
		}
		for _, n := range staged {
			if !have[n] {
				names = append(names, n)
			}
		}
		sort.Strings(names)
	}
	return names, nil
}

func (o *Overlay) Remove(ctx context.Context, name string) error {
	if isLock(name) {
		return o.Staging.Remove(ctx, name)
	}
	return backend.ErrReadOnly
}

func (o *Overlay) Location() string { return o.Mirror.Location() }

func (o *Overlay) Close() error {
	return errors.Join(o.Mirror.Close(), o.Staging.Close())
}

// RestorePlan is what a restore reads from tape: the parts of the needed
// objects, sorted by tape, file and block.
type RestorePlan struct {
	Parts   []CatalogEntry
	Objects map[string]CatalogEntry // one entry per object (size, checksum)
	Bytes   int64
}

// Seqs returns the tapes the plan reads, in order.
func (p *RestorePlan) Seqs() []int {
	var out []int
	for _, e := range p.Parts {
		if len(out) == 0 || out[len(out)-1] != e.Seq {
			out = append(out, e.Seq)
		}
	}
	return out
}

// PlanRestore finds the parts of the named objects in the catalogs (the
// newest session that holds an object whole wins).
func PlanRestore(cats []*Catalog, names []string) (*RestorePlan, error) {
	byName := map[string][]CatalogEntry{}
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	for i := len(cats) - 1; i >= 0; i-- {
		parts := map[string][]CatalogEntry{}
		for _, e := range cats[i].Entries {
			if want[e.Name] && byName[e.Name] == nil {
				parts[e.Name] = append(parts[e.Name], e)
			}
		}
		for n, ps := range parts {
			sort.Slice(ps, func(a, b int) bool { return ps[a].Offset < ps[b].Offset })
			var off int64
			ok := true
			for _, p := range ps {
				if p.Offset != off || p.Size != ps[0].Size || p.SHA256 != ps[0].SHA256 {
					ok = false
					break
				}
				off += p.Length
			}
			if ok && off == ps[0].Size {
				byName[n] = ps
			}
		}
	}
	plan := &RestorePlan{Objects: map[string]CatalogEntry{}}
	for _, n := range names {
		ps := byName[n]
		if ps == nil {
			return nil, fmt.Errorf("%s is in no session catalog of the tape set", n)
		}
		if _, dup := plan.Objects[n]; dup {
			continue
		}
		plan.Objects[n] = ps[0]
		plan.Parts = append(plan.Parts, ps...)
		plan.Bytes += ps[0].Size
	}
	sort.Slice(plan.Parts, func(a, b int) bool {
		x, y := plan.Parts[a], plan.Parts[b]
		if x.Seq != y.Seq {
			return x.Seq < y.Seq
		}
		if x.File != y.File {
			return x.File < y.File
		}
		return x.Block < y.Block
	})
	return plan, nil
}

// stagingMargin is free space kept beyond what a restore stages.
const stagingMargin = 256 << 20

// Stage reads the plan's parts from the set's tapes into dir (a folder of
// the repository layout) and checks every object's SHA-256. It asks lib
// for each tape in turn.
func Stage(ctx context.Context, lib *Library, state *SetState, key []byte, plan *RestorePlan, dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if u, err := diskFree(dir); err == nil && u < uint64(plan.Bytes)+stagingMargin { // #nosec G115 -- sizes are not negative
		return fmt.Errorf("not enough free space to stage %d MiB from tape in %s (%d MiB free)", plan.Bytes>>20, dir, u>>20)
	}
	var r *Reader
	seq := 0
	for _, e := range plan.Parts {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !ValidObjectName(e.Name) || !isPack(e.Name) {
			return fmt.Errorf("tape restore: %q is not a pack name", e.Name)
		}
		if e.Seq != seq {
			if e.Seq < 1 || e.Seq > len(state.Tapes) {
				return fmt.Errorf("tape %d of set %s is not known on this agent", e.Seq, state.SetID)
			}
			t := state.Tapes[e.Seq-1]
			lb, err := lib.LoadTape(ctx, Want{SetID: state.SetID, Seq: t.Seq, UUID: t.UUID, Barcode: t.Barcode}, key)
			if err != nil {
				return err
			}
			r, seq = NewReader(lib.Drive, lb), e.Seq
		}
		if err := stagePart(ctx, r, e, dir); err != nil {
			return err
		}
	}
	for name, e := range plan.Objects {
		if err := checkStaged(filepath.Join(dir, filepath.FromSlash(name)), e); err != nil {
			return err
		}
	}
	return nil
}

func stagePart(ctx context.Context, r *Reader, e CatalogEntry, dir string) error {
	path := filepath.Join(dir, filepath.FromSlash(e.Name))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|noFollow, 0o600) // #nosec G304 -- a checked object name below the staging folder; no links followed
	if err != nil {
		return err
	}
	off := e.Offset
	err = r.ReadPart(ctx, e, func(p []byte) error {
		if _, err := f.WriteAt(p, off); err != nil {
			return err
		}
		off += int64(len(p))
		return nil
	})
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

func checkStaged(path string, e CatalogEntry) error {
	f, err := os.OpenFile(path, os.O_RDONLY|noFollow, 0) // #nosec G304 -- a checked object name below the staging folder; no links followed
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, e.Size+1))
	if err != nil {
		return err
	}
	if n != e.Size || hex.EncodeToString(h.Sum(nil)) != e.SHA256 {
		return fmt.Errorf("%s read from tape does not match its checksum (damaged tape?)", e.Name)
	}
	return nil
}

func diskFree(dir string) (uint64, error) {
	l, err := backend.OpenLocal(dir)
	if err != nil {
		return 0, err
	}
	u, err := l.Usage(context.Background())
	if err != nil || u.Total == 0 {
		return 0, errors.New("free space not known")
	}
	return u.Free, nil
}
