package gws

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/max-zit/backupzit/internal/repo"
	"github.com/restic/chunker"
)

// The storing side of a backup. Several accounts are read at once, so
// nothing here belongs to one folder: every folder has a chunk writer of its
// own (pool), and what all share is behind backup.mu.

type backup struct {
	r     *repo.Repository
	c     *Client
	opts  Options
	start time.Time
	// mailEnd is when the download of new messages ends (Options.MailBudget).
	mailEnd time.Time
	ignore  map[string]bool // Options.Ignore, lower case

	mu          sync.Mutex
	stats       repo.SnapshotStats
	ignored     int
	itemErrs    []string
	notExported int
	mailLeft    int
	notes       []string // parts that were kept, for Result.Skipped
}

// item is a file to store.
type item struct {
	name  string
	mtime time.Time
	size  int64
	sized bool // size is known before reading
	open  func(context.Context) (io.ReadCloser, error)
	// decode turns the download into the content (nil: it is the content).
	decode func(io.Reader) io.Reader
}

// repoError marks failures of the repository, which end the backup.
type repoError struct{ err error }

func (e *repoError) Error() string { return e.err.Error() }
func (e *repoError) Unwrap() error { return e.err }

// setupError marks a mistake in the set-up that every account would meet; it
// ends the backup.
type setupError struct{ err error }

func (e *setupError) Error() string { return e.err.Error() }
func (e *setupError) Unwrap() error { return e.err }

// fatal reports an error that ends the backup and not only one account.
func fatal(ctx context.Context, err error) bool {
	var re *repoError
	var se *setupError
	return errors.As(err, &re) || errors.As(err, &se) || ctx.Err() != nil
}

// sink stores the content of one download goroutine.
type sink struct {
	bw  *repo.BlobWriter
	buf []byte // grows to the largest chunk seen: most messages are small
}

// writeWorkers are the compressing goroutines of one folder's writer: with
// several accounts at once, the default of one writer (all processors) for
// each of them would only cost memory.
const writeWorkers = 2

// pool calls fn for 0..n-1 on several goroutines, which share a chunk writer;
// an error of fn ends it. The writer is closed when pool returns, before the
// caller saves the folder's tree: nothing may refer to blobs that are not in
// a pack yet.
func (b *backup) pool(ctx context.Context, n int, fn func(ctx context.Context, w *sink, i int) error) error {
	if n == 0 {
		return ctx.Err()
	}
	bw, err := repo.NewBlobWriter(ctx, b.r, writeWorkers)
	if err != nil {
		return &repoError{err}
	}
	defer func() { _ = bw.Close() }()
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	work := make(chan int)
	var wg sync.WaitGroup
	var first error
	var once sync.Once
	for range min(b.opts.Workers, n) {
		wg.Go(func() {
			w := &sink{bw: bw}
			for i := range work {
				if err := fn(wctx, w, i); err != nil {
					once.Do(func() { first = err; cancel() })
				}
			}
		})
	}
feed:
	for i := range n {
		select {
		case work <- i:
		case <-wctx.Done():
			break feed
		}
	}
	close(work)
	wg.Wait()
	if first != nil {
		return first
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := bw.Close(); err != nil {
		return &repoError{err} // a pack upload error ends the backup
	}
	return nil
}

// files stores the items of one folder, downloading those that changed since
// the previous backup in parallel.
func (b *backup) files(ctx context.Context, at string, items []item, ptree *repo.Tree) ([]repo.Node, error) {
	nodes := make([]repo.Node, len(items))
	ok := make([]bool, len(items))
	// previous is the stored version of an item, if its data is all there.
	previous := func(i int) *repo.Node {
		if ptree == nil {
			return nil
		}
		if p := ptree.Find(items[i].name); p != nil && p.Type == repo.NodeFile && b.allKnown(p.Content) {
			return p
		}
		return nil
	}
	keep := func(i int, p *repo.Node) {
		nodes[i].Content, nodes[i].Size, nodes[i].ModTime = p.Content, p.Size, p.ModTime
		ok[i] = true
		b.countUnchanged(p.Size)
	}
	var todo []int
	for i, it := range items {
		nodes[i] = fileNode(it.name, it.mtime)
		p := previous(i)
		if p != nil && p.ModTime.Equal(nodes[i].ModTime) && (!it.sized || p.Size == uint64(it.size)) { // #nosec G115 -- sizes are not negative
			keep(i, p)
			continue
		}
		if b.ignore[strings.ToLower(at+"/"+it.name)] {
			b.countIgnored()
			// An ignored item is not downloaded; one the previous backup
			// holds keeps that version, so it does not drop out of the
			// newer snapshots.
			if p != nil {
				keep(i, p)
			}
			continue
		}
		todo = append(todo, i)
	}
	err := b.pool(ctx, len(todo), func(ctx context.Context, w *sink, k int) error {
		i := todo[k]
		content, size, err := b.store(ctx, items[i], w)
		if err != nil {
			if fatal(ctx, err) {
				return err
			}
			if IsNotFound(err) {
				return nil // deleted while the backup runs
			}
			b.addItemError(at+"/"+items[i].name, err)
			// The version the previous backup holds stays in this snapshot,
			// as for an ignored item: otherwise each failed run drops it.
			if p := previous(i); p != nil {
				keep(i, p)
			}
			return nil
		}
		nodes[i].Content, nodes[i].Size = content, size
		ok[i] = true
		b.countStored(size, ptree == nil || ptree.Find(items[i].name) == nil)
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := nodes[:0]
	for i, n := range nodes {
		if ok[i] {
			out = append(out, n)
		}
	}
	return out, nil
}

func fileNode(name string, mtime time.Time) repo.Node {
	return repo.Node{Name: name, Type: repo.NodeFile, Mode: 0o644, ModTime: stamp(mtime)}
}

// stamp makes a time from Google one that a snapshot can hold: one outside
// the years 1 to 9999 cannot be written and would end the whole backup.
func stamp(t time.Time) time.Time {
	t = t.UTC()
	if y := t.Year(); y < 1 || y > 9999 || t.IsZero() {
		return time.Unix(0, 0).UTC()
	}
	return t
}

// parseTime reads a time of an answer; one that cannot be read is zero.
func parseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

// store downloads one item into the repository, once more if the download
// stopped making progress or was cut off. What the first try stored is found again by its
// content, so nothing is kept twice.
func (b *backup) store(ctx context.Context, it item, w *sink) ([]repo.ID, uint64, error) {
	ids, size, err := b.storeOnce(ctx, it, w)
	if (errors.Is(err, errNoProgress) || errors.Is(err, errCutOff)) && ctx.Err() == nil {
		ids, size, err = b.storeOnce(ctx, it, w)
	}
	return ids, size, err
}

func (b *backup) storeOnce(ctx context.Context, it item, w *sink) ([]repo.ID, uint64, error) {
	// The download has its own context: a stalled one is cancelled alone,
	// the run goes on with the next item.
	dctx, cancel := context.WithCancel(ctx)
	defer cancel()
	rc, err := it.open(dctx)
	if err != nil {
		return nil, 0, err
	}
	g := guardDownload(dctx, cancel, rc)
	defer g.Close()
	var src io.Reader = g
	if it.decode != nil {
		src = it.decode(g)
	}
	chk := chunker.New(wholeReader{src}, b.r.ChunkerPolynomial())
	var ids []repo.ID
	var size uint64
	for {
		c, err := chk.Next(w.buf)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, 0, err
		}
		w.buf = c.Data
		size += uint64(c.Length)
		id, _, err := w.bw.Save(ctx, repo.DataBlob, c.Data)
		if err != nil {
			return nil, 0, &repoError{err}
		}
		ids = append(ids, id)
	}
	return ids, size, nil
}

// errCutOff: a download ended before its end.
var errCutOff = errors.New("the download from Google ended too early")

// wholeReader gives a download that is cut off an error of its own: the
// chunker takes io.ErrUnexpectedEOF for a short read and would ask again
// without end.
type wholeReader struct{ r io.Reader }

func (w wholeReader) Read(p []byte) (int, error) {
	n, err := w.r.Read(p)
	if errors.Is(err, io.ErrUnexpectedEOF) {
		err = errCutOff
	}
	return n, err
}

func (b *backup) allKnown(ids []repo.ID) bool {
	idx := b.r.Index()
	for _, id := range ids {
		if !idx.Reusable(repo.BlobHandle{Type: repo.DataBlob, ID: id}) {
			return false
		}
	}
	return true
}

func (b *backup) count(fn func(*repo.SnapshotStats)) {
	b.mu.Lock()
	fn(&b.stats)
	s := b.stats
	b.mu.Unlock()
	if b.opts.Progress != nil {
		b.opts.Progress(&s)
	}
}

func (b *backup) countUnchanged(size uint64) {
	b.count(func(s *repo.SnapshotStats) { s.Files++; s.FilesSkipped++; s.Bytes += size })
}

func (b *backup) countStored(size uint64, isNew bool) {
	b.count(func(s *repo.SnapshotStats) {
		s.Files++
		s.Bytes += size
		s.BytesRead += size
		if isNew {
			s.FilesNew++
		} else {
			s.FilesChanged++
		}
	})
}

func (b *backup) countIgnored() {
	b.mu.Lock()
	b.ignored++
	b.mu.Unlock()
}

// maxErrors bounds the error lines of a snapshot: an account whose every
// message fails would else write hundreds of thousands of them.
const maxErrors = 10000

func (b *backup) addError(at string, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.stats.Errors) < maxErrors {
		b.stats.Errors = append(b.stats.Errors, fmt.Sprintf("%s: %v", at, err))
	}
}

// addItemError records the error of a single item and its path, which the
// console offers to ignore on later runs.
func (b *backup) addItemError(path string, err error) {
	b.addError(path, err)
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.itemErrs) < MaxItemErrors && len(path) <= MaxItemPath {
		b.itemErrs = append(b.itemErrs, path)
	}
}

// dirNode saves a folder's tree.
func (b *backup) dirNode(ctx context.Context, name string, t *repo.Tree) (repo.Node, error) {
	t.Sort()
	id, err := b.r.SaveTree(ctx, t)
	if err != nil {
		return repo.Node{}, &repoError{err}
	}
	b.count(func(s *repo.SnapshotStats) { s.Dirs++ })
	return repo.Node{Name: name, Type: repo.NodeDir, Mode: uint32(fs.ModeDir | 0o755), ModTime: b.start.UTC(), Subtree: &id}, nil
}

// subtree is the folder name in a tree of the previous backup, or nil.
func (b *backup) subtree(ctx context.Context, t *repo.Tree, name string) *repo.Tree {
	if t == nil {
		return nil
	}
	return b.nodeTree(ctx, t.Find(name))
}

func (b *backup) nodeTree(ctx context.Context, n *repo.Node) *repo.Tree {
	if n == nil || n.Type != repo.NodeDir || n.Subtree == nil {
		return nil
	}
	st, err := b.r.LoadTree(ctx, *n.Subtree)
	if err != nil {
		return nil
	}
	return st
}

// keep takes over a folder of the previous backup as it is (ok false: there
// is none), because it cannot be read now. Without this, retention would
// delete the last copy with the older backups.
func (b *backup) keep(ctx context.Context, name string, ptree *repo.Tree) (repo.Node, bool, error) {
	if ptree == nil {
		return repo.Node{}, false, nil
	}
	n, err := b.dirNode(ctx, name, ptree)
	if err != nil {
		return n, false, err
	}
	// Counted as unchanged: the backup would else seem to have lost these
	// files, as after a mass deletion.
	return n, true, b.countKept(ctx, ptree)
}

func (b *backup) countKept(ctx context.Context, t *repo.Tree) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var files, bytes uint64
	for i := range t.Nodes {
		n := &t.Nodes[i]
		if n.Type == repo.NodeFile {
			files++
			bytes += n.Size
		}
		// One that cannot be read is told by the data check, as for every
		// backup that holds it.
		if st := b.nodeTree(ctx, n); st != nil {
			if err := b.countKept(ctx, st); err != nil {
				return err
			}
		}
	}
	b.count(func(s *repo.SnapshotStats) { s.Files += files; s.FilesSkipped += files; s.Bytes += bytes })
	return nil
}

// idHash is a short hash of a Google ID, which keeps names unique. Unchanged
// messages are recognised by it alone, so it is long enough (64 bits) that
// two messages of a large mailbox do not share one.
func idHash(id string) string {
	h := sha256.Sum256([]byte(id))
	return hex.EncodeToString(h[:])[:16]
}

// cleanName makes a name valid as a file name on Windows and Linux and at
// most max characters long.
func cleanName(s string, max int) string {
	var sb strings.Builder
	for _, r := range s {
		switch {
		case r < 32 || r >= 0x7f && r < 0xa0 || r == utf8.RuneError:
			sb.WriteRune(' ')
		case strings.ContainsRune(`<>:"/\|?*`, r):
			sb.WriteRune('_')
		default:
			sb.WriteRune(r)
		}
	}
	out := strings.Join(strings.Fields(sb.String()), " ")
	if utf8.RuneCountInString(out) > max {
		out = string([]rune(out)[:max])
	}
	out = strings.TrimRight(out, ". ")
	switch strings.ToUpper(out) {
	case "", ".", "..":
		return "_"
	case "CON", "PRN", "AUX", "NUL", "COM1", "COM2", "COM3", "COM4", "LPT1", "LPT2", "LPT3":
		return out + "_"
	}
	return out
}

// uniqueName adds " (2)", " (3)"... to a name already used in a folder.
func uniqueName(used map[string]bool, name string) string {
	key := strings.ToLower(name)
	if !used[key] {
		used[key] = true
		return name
	}
	base, ext := splitExt(name)
	for k := 2; ; k++ {
		c := fmt.Sprintf("%s (%d)%s", base, k, ext)
		if !used[strings.ToLower(c)] {
			used[strings.ToLower(c)] = true
			return c
		}
	}
}

// splitExt splits a file name before its extension.
func splitExt(name string) (string, string) {
	if i := strings.LastIndex(name, "."); i > 0 && len(name)-i <= 16 {
		return name[:i], name[i:]
	}
	return name, ""
}

// named is an entry of a folder of Google Drive, or another list in which
// names may repeat.
type named struct {
	id, name string
	file     bool // the name may have an extension
}

// stableNames gives each entry a name of its own. All entries of a repeated
// name get a hash of their ID: a number would depend on the order in the
// list and could change between runs. reserved are names used otherwise.
func stableNames(es []named, reserved ...string) []string {
	n := map[string]int{}
	used := map[string]bool{}
	for _, r := range reserved {
		n[strings.ToLower(r)]++
		used[strings.ToLower(r)] = true
	}
	for _, e := range es {
		n[strings.ToLower(e.name)]++
	}
	out := make([]string, len(es))
	for i, e := range es {
		name := e.name
		if n[strings.ToLower(name)] > 1 {
			base, ext := name, ""
			if e.file {
				base, ext = splitExt(name)
			}
			name = base + " [" + idHash(e.id) + "]" + ext
		}
		out[i] = uniqueName(used, name)
	}
	return out
}

// listed reports whether a value is in a list (without case).
func listed(list []string, s string) bool {
	for _, x := range list {
		if strings.EqualFold(strings.TrimSpace(x), strings.TrimSpace(s)) {
			return true
		}
	}
	return false
}

// sortedCopy is a sorted copy of a list.
func sortedCopy(l []string) []string {
	l = append([]string(nil), l...)
	sort.Strings(l)
	return l
}
