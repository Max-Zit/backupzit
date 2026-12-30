package repo

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
)

// CopyOfTag marks a snapshot copied from another repository:
// "copy-of:<source snapshot id>".
const CopyOfTag = "copy-of:"

// CopyStats summarizes a copy.
type CopyStats struct {
	Snapshots int `json:"snapshots"`         // snapshots copied
	Skipped   int `json:"snapshots_skipped"` // already in the destination
	// OtherCopies are the snapshots copied although the destination holds a
	// copy of another job.
	OtherCopies int    `json:"snapshots_other_copies,omitempty"`
	Blobs       int    `json:"blobs"`        // blobs uploaded
	BytesRead   uint64 `json:"bytes_read"`   // plaintext bytes copied
	BytesStored uint64 `json:"bytes_stored"` // bytes uploaded to the destination
	// 0.62 (#75): First marks the first copy of the job to the destination
	// (everything is transferred); Packed is what was read from the
	// source's packs; ReadSeconds and WriteSeconds the time with a read
	// from the source or an upload to the destination in flight (which
	// side is slow); Seconds the copy's duration.
	First        bool    `json:"first,omitempty"`
	Packed       uint64  `json:"packed,omitempty"`
	ReadSeconds  float64 `json:"read_seconds,omitempty"`
	WriteSeconds float64 `json:"write_seconds,omitempty"`
	Seconds      float64 `json:"seconds,omitempty"`
	// Unreadable names the source backups that could not be read and were
	// left out, with the reason (MED 11a); the caller reports them.
	Unreadable []string `json:"-"`
}

// Add adds the numbers of another part of the same copy.
func (s *CopyStats) Add(o *CopyStats) {
	s.Snapshots += o.Snapshots
	s.Skipped += o.Skipped
	s.OtherCopies += o.OtherCopies
	s.Blobs += o.Blobs
	s.BytesRead += o.BytesRead
	s.BytesStored += o.BytesStored
	s.First = s.First || o.First
	s.Packed += o.Packed
	s.ReadSeconds += o.ReadSeconds
	s.WriteSeconds += o.WriteSeconds
	s.Seconds += o.Seconds
	s.Unreadable = append(s.Unreadable, o.Unreadable...)
}

// The phases a copy reports.
const (
	CopyPlanning = "plan" // finding the data the destination lacks
	CopyTransfer = "copy" // reading it from the source and storing it
)

// CopyProgress is how far a copy is.
type CopyProgress struct {
	Phase     string
	Snapshot  int       // the backup worked on, 1-based
	Snapshots int       // the backups to copy (not those copied before)
	Time      time.Time // the time of that backup
	// Done of Total bytes of the source's packs are copied; Total is exact
	// once the planning is done (it adds up what the destination lacks).
	Done, Total uint64
	First       bool
}

// CopyOptions are the optional settings of Copy.
type CopyOptions struct {
	// JobTag is the tag of the copy job ("job:N"): without a copy of it in
	// the destination yet, the copy is its first (CopyStats.First). Only the
	// job's own copies count as copied: those of another job go when that
	// job's retention removes them.
	JobTag string
	// Foreign, if set, names copies that are not the job's although they
	// carry its tag (made by another console).
	Foreign  func(*Snapshot) bool
	Progress func(CopyProgress)
}

// Copy copies snapshots from src to dst (both opened with their own keys).
// Only blobs missing in dst are transferred, so repeated copies upload just
// the new data. Snapshots already copied earlier (by the same job) are skipped. Copies get
// tags (replacing the source's) plus "copy-of:<id>", and RecoveredTags when
// the source is a recovered point. The caller holds
// locks on both repositories. A snapshot that cannot be read is left out
// (CopyStats.Unreadable); the error is returned only when none can be.
//
// First the blobs each snapshot needs and dst lacks are found (each with
// the first snapshot that needs it), which gives the exact amount to copy.
// Then each snapshot's blobs are read in pack order, several neighbouring
// blobs with one request and a few requests at once (ReadConcurrency), and
// stored through a BlobWriter; the snapshot is saved after its blobs.
// Reading blob by blob in no order cost hundreds of thousands of small
// reads on a share for a large repository (#75).
func Copy(ctx context.Context, src, dst *Repository, sns []*Snapshot, tags []string, opts *CopyOptions) (*CopyStats, []*Snapshot, error) {
	if opts == nil {
		opts = &CopyOptions{}
	}
	start := time.Now()
	st := &CopyStats{}
	existing, err := dst.ListSnapshots(ctx)
	if err != nil {
		return nil, nil, err
	}
	have, others := map[string]bool{}, map[string]bool{}
	jobSeen := false
	for _, sn := range existing {
		tagged := slices.Contains(sn.Tags, opts.JobTag) && (opts.Foreign == nil || !opts.Foreign(sn))
		jobSeen = jobSeen || tagged
		for _, t := range sn.Tags {
			if id, ok := strings.CutPrefix(t, CopyOfTag); ok {
				if tagged || opts.JobTag == "" {
					have[id] = true
				} else {
					others[id] = true
				}
			}
		}
	}
	st.First = opts.JobTag != "" && !jobSeen
	var todo []*Snapshot
	for _, sn := range sns {
		if have[sn.ID.String()] {
			st.Skipped++
		} else {
			todo = append(todo, sn)
		}
	}
	p := CopyProgress{Snapshots: len(todo), First: st.First}
	report := func() {
		if opts.Progress != nil {
			opts.Progress(p)
		}
	}

	// Plan. A snapshot that cannot be read (damaged or missing data in the
	// source) is left out and the others are still copied: one damaged old
	// backup must not block the copy of every newer one until the source's
	// retention removes it, which with monthly or yearly retention takes
	// years (MED 11a). Its error goes to CopyStats.Unreadable; only when no
	// snapshot to copy can be read does Copy return an error.
	plan := make([][]copyBlob, 0, len(todo))
	planned := make([]*Snapshot, 0, len(todo))
	assigned := map[BlobHandle]bool{}
	var planErr error
	p.Phase = CopyPlanning
	for i, sn := range todo {
		if err := ctx.Err(); err != nil {
			return st, nil, err
		}
		p.Snapshot, p.Time = i+1, sn.Time
		report()
		var need []copyBlob
		blobs, err := src.BlobsOf(ctx, []*Snapshot{sn})
		if err == nil {
			for h := range blobs {
				if assigned[h] || dst.hasBlob(h) {
					continue
				}
				loc, ok := src.idx.Lookup(h)
				if !ok {
					err = fmt.Errorf("blob %s not found in index", h.ID.Short())
					break
				}
				need = append(need, copyBlob{h: h, loc: loc})
			}
		}
		if err != nil {
			if cerr := ctx.Err(); cerr != nil {
				return st, nil, cerr
			}
			if planErr == nil {
				planErr = fmt.Errorf("snapshot %s: %w", sn.ID.Short(), err)
			}
			st.Unreadable = append(st.Unreadable, fmt.Sprintf("backup %s of %s not copied, it cannot be read: %v",
				sn.ID.Short(), sn.Time.Local().Format("2006-01-02 15:04"), err))
			continue
		}
		// Assigned only once the snapshot is planned completely: a blob of
		// one left out is still copied with the next snapshot that needs it.
		for _, b := range need {
			assigned[b.h] = true
			p.Total += uint64(b.loc.Length)
		}
		planned = append(planned, sn)
		plan = append(plan, need)
	}
	assigned = nil
	todo = planned
	p.Snapshots = len(todo)
	if len(todo) > 0 {
		planErr = nil // the others are copied; the caller reports Unreadable
	}

	var copied []*Snapshot
	before := dst.Stats()
	reads := &busyTimer{}
	finish := func(err error) (*CopyStats, []*Snapshot, error) {
		after := dst.Stats()
		st.BytesStored = after.StoredBytes - before.StoredBytes
		st.WriteSeconds = (after.UploadBusy - before.UploadBusy).Seconds()
		st.ReadSeconds = reads.total().Seconds()
		st.Packed = p.Done
		st.Seconds = time.Since(start).Seconds()
		return st, copied, err
	}
	p.Phase = CopyTransfer
	// Blobs planned with a backup that then could not be read: a later one that
	// needs them too brings them itself.
	carry := map[BlobHandle]copyBlob{}
	for i, sn := range todo {
		if err := ctx.Err(); err != nil {
			return finish(err)
		}
		p.Snapshot, p.Time = i+1, sn.Time
		report()
		if len(carry) > 0 {
			blobs, err := src.BlobsOf(ctx, []*Snapshot{sn})
			if err != nil {
				return finish(fmt.Errorf("snapshot %s: %w", sn.ID.Short(), err))
			}
			for h := range blobs {
				if b, ok := carry[h]; ok && !dst.hasBlob(h) {
					plan[i] = append(plan[i], b)
					p.Total += uint64(b.loc.Length)
				}
			}
		}
		began := p.Done
		if err := copyBlobs(ctx, src, dst, plan[i], st, &p, reads, report); err != nil {
			if ctx.Err() != nil || !errors.Is(err, errDamagedData) {
				return finish(fmt.Errorf("snapshot %s: %w", sn.ID.Short(), err))
			}
			// One damaged block must not keep every newer backup from being
			// copied: like a backup whose lists cannot be read, above.
			if planErr == nil {
				planErr = fmt.Errorf("snapshot %s: %w", sn.ID.Short(), err)
			}
			st.Unreadable = append(st.Unreadable, fmt.Sprintf("backup %s of %s not copied, it cannot be read: %v",
				sn.ID.Short(), sn.Time.Local().Format("2006-01-02 15:04"), err))
			var planned uint64
			for _, b := range plan[i] {
				carry[b.h] = b
				planned += uint64(b.loc.Length)
			}
			p.Total -= planned - (p.Done - began) // the rest is not copied
			plan[i] = nil
			continue
		}
		plan[i] = nil
		// Snapshots reference only blobs that are already stored.
		if err := dst.Flush(ctx); err != nil {
			return finish(err)
		}
		c := *sn
		c.ID = ID{}
		c.Parent = nil
		c.Tags = append(append([]string{}, tags...), CopyOfTag+sn.ID.String())
		if sn.Recovered() {
			// Only part of a backup: the copy's retention must know it too.
			c.Tags = append(c.Tags, RecoveredTags...)
		}
		if _, err := dst.SaveSnapshot(ctx, &c); err != nil {
			return finish(err)
		}
		copied = append(copied, &c)
		st.Snapshots++
		if others[sn.ID.String()] {
			st.OtherCopies++
		}
	}
	if st.Snapshots > 0 {
		planErr = nil // the others are copied; the caller reports Unreadable
	}
	return finish(planErr)
}

// errDamagedData: the source's data itself is damaged or missing, not the
// connection to it: reading it again does not help.
var errDamagedData = errors.New("damaged data")

// packCut tells whether a range could not be read because the pack is gone or
// shorter than the index says.
func (r *Repository) packCut(ctx context.Context, c *copyRange) bool {
	if errors.Is(c.err, backend.ErrNotFound) {
		// Only the pack, not the whole repository (a share that went away).
		_, err := r.be.Size(ctx, "config")
		return err == nil
	}
	size, err := r.be.Size(ctx, packName(c.pack))
	return err == nil && size >= 0 && uint64(size) < c.off+c.n
}

type copyBlob struct {
	h   BlobHandle
	loc Location
}

// copyRange is neighbouring blobs of one pack, read with one request.
type copyRange struct {
	pack   ID
	off, n uint64
	blobs  []copyBlob
	done   chan struct{}
	data   []byte
	err    error
}

const (
	copyRangeMax = 4 << 20   // bytes per request
	copyRangeGap = 256 << 10 // bytes between two blobs read along rather than in a request of their own
)

// copyRanges sorts blobs by pack and offset and groups them into ranges.
func copyRanges(blobs []copyBlob) []*copyRange {
	slices.SortFunc(blobs, func(a, b copyBlob) int {
		if c := bytes.Compare(a.loc.Pack[:], b.loc.Pack[:]); c != 0 {
			return c
		}
		return cmp.Compare(a.loc.Offset, b.loc.Offset)
	})
	var out []*copyRange
	for _, b := range blobs {
		off, end := uint64(b.loc.Offset), uint64(b.loc.Offset)+uint64(b.loc.Length)
		if n := len(out); n > 0 {
			r := out[n-1]
			if r.pack == b.loc.Pack && off >= r.off+r.n && off <= r.off+r.n+copyRangeGap && end-r.off <= copyRangeMax {
				r.n = end - r.off
				r.blobs = append(r.blobs, b)
				continue
			}
		}
		out = append(out, &copyRange{pack: b.loc.Pack, off: off, n: end - off, blobs: []copyBlob{b}})
	}
	return out
}

// copyBlobs reads blobs from src a few ranges ahead, in order, and stores
// them in dst.
func copyBlobs(ctx context.Context, src, dst *Repository, blobs []copyBlob, st *CopyStats, p *CopyProgress, reads *busyTimer, report func()) error {
	if len(blobs) == 0 {
		return nil
	}
	ranges := copyRanges(blobs)
	bw, err := NewBlobWriter(ctx, dst, 0)
	if err != nil {
		return err
	}
	defer func() { _ = bw.Close() }()
	rctx, stop := context.WithCancel(ctx)
	n := src.ReadConcurrency()
	queue := make(chan *copyRange, len(ranges))
	var wg sync.WaitGroup
	defer func() { // no read outlives the copy
		stop()
		wg.Wait()
	}()
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for r := range queue {
				if err := rctx.Err(); err != nil {
					r.err = err
				} else {
					reads.begin()
					r.data, r.err = src.be.LoadRange(rctx, packName(r.pack), int64(r.off), int(r.n)) // #nosec G115 -- offsets and lengths of one pack
					reads.end()
					if r.err == nil && uint64(len(r.data)) != r.n {
						r.err = fmt.Errorf("read %d bytes, want %d", len(r.data), r.n)
					}
				}
				close(r.done)
			}
		}()
	}
	// The readers start at most window ranges ahead of the one stored.
	window := 2 * n
	next := 0
	feed := func(upTo int) {
		for ; next < len(ranges) && next <= upTo; next++ {
			ranges[next].done = make(chan struct{})
			queue <- ranges[next]
		}
	}
	defer close(queue)
	lastReport := time.Now()
	for i, r := range ranges {
		feed(i + window)
		select {
		case <-r.done:
		case <-ctx.Done():
			return ctx.Err()
		}
		if r.err != nil {
			if ctx.Err() == nil && src.packCut(ctx, r) {
				return fmt.Errorf("read pack %s: %w (%w)", r.pack.Short(), r.err, errDamagedData)
			}
			return fmt.Errorf("read pack %s: %w", r.pack.Short(), r.err)
		}
		for _, b := range r.blobs {
			rel := uint64(b.loc.Offset) - r.off
			data, err := src.decodeBlob(b.h.ID, b.h.Type, r.data[rel:rel+uint64(b.loc.Length)], b.loc.Raw)
			if err != nil {
				return fmt.Errorf("read blob %s: %w (%w)", b.h.ID.Short(), err, errDamagedData)
			}
			_, added, err := bw.SaveHashed(ctx, b.h.Type, b.h.ID, data)
			if err != nil {
				return err
			}
			if added {
				st.Blobs++
				st.BytesRead += uint64(len(data))
			}
			p.Done += uint64(b.loc.Length)
		}
		r.data = nil
		if time.Since(lastReport) >= time.Second || i == len(ranges)-1 {
			report()
			lastReport = time.Now()
		}
	}
	return bw.Close()
}

// busyTimer adds up the time with at least one operation in flight.
type busyTimer struct {
	mu     sync.Mutex
	active int
	since  time.Time
	busy   time.Duration
}

func (t *busyTimer) begin() {
	t.mu.Lock()
	if t.active == 0 {
		t.since = time.Now()
	}
	t.active++
	t.mu.Unlock()
}

func (t *busyTimer) end() {
	t.mu.Lock()
	t.active--
	if t.active == 0 {
		t.busy += time.Since(t.since)
	}
	t.mu.Unlock()
}

func (t *busyTimer) total() time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.active > 0 {
		return t.busy + time.Since(t.since)
	}
	return t.busy
}

func (r *Repository) hasBlob(h BlobHandle) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, pending := r.pending[h]
	return pending || r.idx.Reusable(h)
}
