package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/fsutil"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/restorer"
	"github.com/max-zit/backupzit/internal/tape"
)

// Tape targets (feature/lto): a copy job's destination can be a tape set
// written through a drive (and a changer) on this agent, Linux only. See
// internal/tape for the format and the mirror kept on the agent.

// isTapeTarget tells whether rs is a storage target of kind "tape".
func isTapeTarget(rs api.Repository) bool {
	return rs.TapeDrive != "" || strings.HasPrefix(rs.URL, "tape:")
}

// tapeRoot is the agent's tape folder of the target.
func tapeRoot(rs api.Repository) string {
	if rs.TapeMirrorDir != "" {
		return rs.TapeMirrorDir
	}
	return tape.DefaultRoot()
}

// tapeRootChecked is tapeRoot, refused when users other than root could
// redirect what the agent writes there (review L4).
func tapeRootChecked(rs api.Repository) (string, error) {
	root := tapeRoot(rs)
	if err := tape.CheckMirrorRoot(root); err != nil {
		return "", err
	}
	return root, nil
}

// pruneTapeFolder removes what the tape folder keeps for nothing (review
// L1): staging folders of restores left behind for over a day, and, when
// the console lists the sets it keeps, the mirrors of this target's sets it
// recycled.
func (a *Agent) pruneTapeFolder(run api.Run, rs api.Repository, root string) {
	for _, p := range tape.PruneStaging(root, 24*time.Hour, time.Now()) {
		a.log.Info("tape: removed an old restore staging folder", "run", run.ID, "path", p)
	}
	if !run.TapePruneMirrors {
		return
	}
	removed, err := tape.PruneMirrors(root, rs.TapeDrive, run.TapeLiveSets)
	for _, id := range removed {
		a.log.Info("tape: removed the mirror of a recycled tape set", "run", run.ID, "set", id)
	}
	if err != nil {
		a.log.Warn("tape: remove mirrors of recycled tape sets", "run", run.ID, "err", err)
	}
}

// openTapeDevices opens the drive (and the changer) of a tape target;
// tests replace it with fakes.
var openTapeDevices = func(rs api.Repository) (tape.Drive, tape.Changer, error) {
	if runtime.GOOS != "linux" {
		return nil, nil, tape.ErrNeedsLinux
	}
	if rs.TapeDrive == "" {
		return nil, nil, errors.New("the tape target names no drive")
	}
	d, err := tape.OpenDrive(rs.TapeDrive)
	if err != nil {
		return nil, nil, err
	}
	if rs.TapeChanger == "" {
		return d, nil, nil
	}
	c, err := tape.OpenChanger(rs.TapeChanger)
	if err != nil {
		_ = d.Close()
		return nil, nil, err
	}
	return d, c, nil
}

// tapeWaiter asks the console for a tape (tape-wait) and waits until a
// user says it is there.
type tapeWaiter interface {
	Wait(ctx context.Context, w api.TapeWait) error
}

// consoleTapeWaiter is the tape-wait exchange with the console: POST what
// is needed, then GET every interval until the answer says continue or
// cancel, the run is cancelled, or timeout passes.
type consoleTapeWaiter struct {
	c        *Client
	log      *slog.Logger
	interval time.Duration
	timeout  time.Duration
}

// tapeWaitAnswer is the console's answer to GET .../tape-wait.
type tapeWaitAnswer struct {
	Continue bool `json:"continue"`
	Cancel   bool `json:"cancel"`
}

func tapeWaitPath(runID int64) string {
	return fmt.Sprintf("%s%d/tape-wait", api.PathRunsPrefix, runID)
}

func (w *consoleTapeWaiter) Wait(ctx context.Context, tw api.TapeWait) error {
	path := tapeWaitPath(tw.RunID)
	if err := w.c.post(ctx, path, tw, nil, true); err != nil {
		return fmt.Errorf("ask the console for a tape: %w", err)
	}
	interval, timeout := w.interval, w.timeout
	if interval <= 0 {
		interval = 15 * time.Second
	}
	if timeout <= 0 {
		timeout = 24 * time.Hour
	}
	deadline := time.Now().Add(timeout)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("no tape was inserted within %s", timeout)
		}
		var ans tapeWaitAnswer
		if err := w.c.get(ctx, path, &ans); err != nil {
			if w.log != nil {
				w.log.Warn("tape wait: asking the console", "run", tw.RunID, "err", err)
			}
			continue
		}
		if ans.Cancel {
			return errors.New("cancelled in the console while waiting for a tape")
		}
		if ans.Continue {
			return nil
		}
	}
}

// get is an authenticated GET of path into out.
func (c *Client) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.cfg.ServerURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.AgentUUID+":"+c.cfg.Secret)
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		var e api.Error
		if json.Unmarshal(b, &e) == nil && e.Error != "" {
			return fmt.Errorf("server: %s", e.Error)
		}
		return fmt.Errorf("server: HTTP %d", resp.StatusCode)
	}
	return json.Unmarshal(b, out)
}

func (a *Agent) waiter() tapeWaiter {
	if a.tapeWait != nil {
		return a.tapeWait
	}
	return &consoleTapeWaiter{c: a.client, log: a.log}
}

// tapeLibrary opens the devices of rs and returns them as a library; the
// close function closes them.
func (a *Agent) tapeLibrary(run api.Run, rs api.Repository, media *tape.MediaState) (*tape.Library, func(), error) {
	d, c, err := openTapeDevices(rs)
	if err != nil {
		return nil, nil, err
	}
	closeAll := func() {
		_ = d.Close()
		if c != nil {
			_ = c.Close()
		}
	}
	lib := &tape.Library{Drive: d, Changer: c, DriveIndex: rs.TapeDriveIndex, Pool: rs.TapePool,
		Recyclable: run.TapeRecyclable, Known: media.Known, Abandoned: media.AbandonedMap(),
		Log: func(msg string, args ...any) { a.log.Info(msg, append([]any{"run", run.ID}, args...)...) }}
	if c != nil {
		// The changer's drive by the drive's serial number, when both tell
		// it: the order of the changer's drives need not be that of the
		// st devices.
		if s, ok := d.(tape.Serialer); ok {
			if serial, err := s.SerialNumber(); err == nil && serial != "" {
				if inv, err := c.Inventory(); err == nil {
					if i := tape.DriveIndexBySerial(inv, serial); i >= 0 {
						lib.DriveIndex = i
					}
				}
			}
		}
	}
	lib.Wait = func(ctx context.Context, w tape.Want) error {
		a.log.Info("waiting for a tape", "run", run.ID, "reason", w.Reason, "seq", w.Seq, "barcode", w.Barcode)
		return a.waiter().Wait(ctx, api.TapeWait{RunID: run.ID, Pool: rs.TapePool, WantUUID: w.UUID,
			WantBarcode: w.Barcode, WantSeq: w.Seq, Reason: w.Reason})
	}
	return lib, closeAll, nil
}

// withDetail adds key: v to a result's Details object.
func withDetail(details json.RawMessage, key string, v any) json.RawMessage {
	m := map[string]json.RawMessage{}
	if len(details) > 0 {
		_ = json.Unmarshal(details, &m)
	}
	b, _ := json.Marshal(v)
	m[key] = b
	out, _ := json.Marshal(m)
	return out
}

// copyToTape copies the source job's backups into a tape set: the open
// set run.TapeSetID (an incremental session) or a new one (a full).
func (a *Agent) copyToTape(ctx context.Context, run api.Run) api.RunResult {
	rs := run.Repository
	root, err := tapeRootChecked(rs)
	if err != nil {
		return failed(err)
	}
	a.pruneTapeFolder(run, rs, root)
	// The tape is made ready first (a user may have to insert one), then
	// the source is opened and locked.
	unlockDrive, err := a.lockTapeDrive(ctx, run, rs)
	if err != nil {
		return failed(err)
	}
	defer unlockDrive()
	media := tape.LoadMediaState(root)
	defer func() {
		if err := media.Save(root); err != nil {
			a.log.Warn("tape: save media state", "err", err)
		}
	}()
	lib, closeDevices, err := a.tapeLibrary(run, rs, media)
	if err != nil {
		return failed(fmt.Errorf("tape: %w", err))
	}
	defer closeDevices()
	sess, err := tape.StartSession(ctx, tape.SessionOptions{Root: root, SetID: run.TapeSetID, FullEvery: run.TapeFullEvery,
		Pool: rs.TapePool, BlockSize: rs.TapeBlockSize, Password: rs.Password, RunID: run.ID, Library: lib, Media: media, Drive: rs.TapeDrive,
		Buffer: tape.BufferOptions{Dir: rs.TapeBufferDir, Chunk: int64(max(1, min(rs.TapeBufferGiB, 200))) << 30,
			Log: func(msg string, args ...any) { a.log.Info(msg, append([]any{"run", run.ID}, args...)...) }}})
	if err != nil {
		return failed(fmt.Errorf("tape: %w", err))
	}
	var dst *repo.Repository
	if sess.New {
		dst, err = repo.Init(ctx, sess.Backend, repo.Password(rs.Password), repo.PackSize(tape.DefaultTapePackSize))
	} else {
		dst, err = repo.Open(ctx, sess.Backend, repo.Password(rs.Password), repo.IndexProgress(a.indexProgress(sess.Backend.Location())))
	}
	if err != nil {
		sess.Abort(ctx)
		return failed(fmt.Errorf("open tape set %s: %w", sess.State.SetID, err))
	}
	defer dst.Close()
	src, closeSrc, err := a.openRepo(ctx, *run.Source, false)
	if err != nil {
		sess.Abort(ctx)
		return failed(fmt.Errorf("open source repository: %w", err))
	}
	defer closeSrc()
	srcLock, err := src.Lock(ctx, false, lockWait)
	if err != nil {
		sess.Abort(ctx)
		return failed(err)
	}
	defer srcLock.Unlock()
	dst.SetSeparateTreePacks(true)
	// On a target without encryption the drive compresses, unless the copy
	// job names a compression of its own (#124).
	byDrive := rs.Compression == repo.CompressionDefault && sess.DriveCompression
	if byDrive {
		dst.SetDataUncompressed(true)
	}
	if rs.Compression != "" {
		if err := dst.SetCompression(rs.Compression); err != nil {
			a.log.Warn("compression level ignored", "err", err)
		}
	}
	dstLock, err := dst.Lock(ctx, false, lockWait)
	if err != nil {
		sess.Abort(ctx)
		return failed(err)
	}
	st, copied, older, source, err := a.copySnapshots(ctx, run, src, dst)
	if err == nil {
		err = dst.Flush(ctx)
	}
	_ = dstLock.Unlock()
	if err != nil {
		sess.Abort(ctx)
		return failed(fmt.Errorf("copy to tape: %w", err))
	}
	a.progressStage(ctx, "", 0, 0)
	cat, err := sess.Commit(ctx)
	if err != nil {
		return failed(fmt.Errorf("tape: %w", err))
	}
	res := a.copyResult(run, st, copied, older, source, "written to tape")
	ts := api.TapeSession{SetID: cat.SetID, Session: cat.Session, Full: sess.New, Records: len(cat.Entries), Snapshots: []string{}}
	for _, e := range cat.Entries {
		ts.Bytes += e.Length
	}
	for _, t := range cat.Tapes {
		m := api.TapeMedia{Barcode: t.Barcode, UUID: t.UUID, Pool: sess.State.Pool, SetID: cat.SetID, Seq: t.Seq, Labeled: true}
		if t.Seq >= 1 && t.Seq <= len(sess.State.Tapes) {
			info := sess.State.Tapes[t.Seq-1]
			m.Full, m.BytesWritten = info.Full, info.Bytes
		}
		ts.Tapes = append(ts.Tapes, m)
	}
	for _, sn := range copied {
		ts.Snapshots = append(ts.Snapshots, sn.ID.String())
	}
	res.Details = withDetail(res.Details, "tape", ts)
	seqs := make([]string, 0, len(ts.Tapes))
	for _, t := range ts.Tapes {
		name := t.Barcode
		if name == "" {
			name = fmt.Sprintf("#%d", t.Seq)
		}
		seqs = append(seqs, name)
	}
	kind := "incremental"
	if sess.New {
		kind = "full"
	}
	res.Message += fmt.Sprintf("; tape set %s, session %d (%s) on tape %s", short(cat.SetID), cat.Session, kind, strings.Join(seqs, ", "))
	if byDrive {
		res.Message += "; compressed by the drive"
	}
	if sess.Note != "" {
		res.Message += "; " + sess.Note
	}
	if n := sess.Backend.BufferNote(); n != "" {
		res.Message += "; " + n
	}
	return res
}

func short(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// restoreFromTape restores files of a backup in a tape set: the data
// packs the selection needs are read from tape into a staging folder,
// then the restore reads the mirror and the staged packs.
func (a *Agent) restoreFromTape(ctx context.Context, run api.Run) api.RunResult {
	rs := run.Repository
	root, err := tapeRootChecked(rs)
	if err != nil {
		return failed(err)
	}
	a.pruneTapeFolder(run, rs, root)
	if run.TapeSetID == "" {
		return failed(errors.New("restore from tape without a tape set"))
	}
	state, cats, mirrorDir, err := tape.OpenSet(root, run.TapeSetID)
	if err != nil {
		return failed(err)
	}
	stagingDir, err := tape.StagingDir(root, run.TapeSetID, run.ID)
	if err != nil {
		return failed(err)
	}
	defer func() { _ = os.RemoveAll(stagingDir) }()
	mirror, err := backend.OpenLocal(mirrorDir)
	if err != nil {
		return failed(err)
	}
	staging, err := backend.OpenLocal(stagingDir)
	if err != nil {
		return failed(err)
	}
	r, err := repo.Open(ctx, &tape.Overlay{Mirror: mirror, Staging: staging}, repo.Password(rs.Password))
	if err != nil {
		return failed(fmt.Errorf("open tape set %s: %w", run.TapeSetID, err))
	}
	defer r.Close()
	lock, err := r.Lock(ctx, false, lockWait)
	if err != nil {
		return failed(err)
	}
	defer lock.Unlock()
	sn, err := r.LoadSnapshot(ctx, run.SnapshotID)
	if err != nil {
		return failed(err)
	}
	if len(sn.Images) > 0 {
		return failed(errors.New("this backup on tape holds disk images: copy it back to disk storage first, only files are restored from tape"))
	}
	names, err := tapePacksFor(ctx, r, sn, run.Includes, mirror)
	if err != nil {
		return failed(err)
	}
	var tapesRead string
	if len(names) > 0 {
		plan, err := tape.PlanRestore(cats, names)
		if err != nil {
			return failed(err)
		}
		unlockDrive, err := a.lockTapeDrive(ctx, run, rs)
		if err != nil {
			return failed(err)
		}
		defer unlockDrive()
		media := tape.LoadMediaState(root)
		defer func() { _ = media.Save(root) }()
		lib, closeDevices, err := a.tapeLibrary(run, rs, media)
		if err != nil {
			return failed(fmt.Errorf("tape: %w", err))
		}
		defer closeDevices()
		var seqs []string
		for _, s := range plan.Seqs() {
			seqs = append(seqs, fmt.Sprint(s))
		}
		tapesRead = strings.Join(seqs, ", ")
		a.log.Info("tape restore: reading from tape", "run", run.ID, "packs", len(names), "bytes", plan.Bytes, "tapes", tapesRead)
		if err := tape.Stage(ctx, lib, state, tape.LabelKey(rs.Password, state.SetID), plan, stagingDir); err != nil {
			return failed(fmt.Errorf("read from tape: %w", err))
		}
	}
	var total uint64
	if len(run.Includes) == 0 {
		total = sn.Stats.Bytes
	}
	st, err := restorer.Run(ctx, r, sn, restorer.Options{
		Target:          run.RestoreTarget,
		Include:         run.Includes,
		Verify:          run.Verify,
		SkipAgentConfig: true,
		Progress: func(_ string, s *restorer.Stats) {
			a.progress(ctx, s.Bytes, max(total, s.Bytes), s.Files)
		},
	})
	if err != nil {
		return failed(err)
	}
	stats, _ := json.Marshal(st)
	res := api.RunResult{Status: api.StatusSuccess, Stats: stats, Errors: st.Errors}
	if tapesRead != "" {
		res.Message = "Read from tape " + tapesRead + " of the set"
	}
	if len(st.Errors) > 0 {
		res.Status = api.StatusWarning
		res.Message = strings.TrimSpace(fmt.Sprintf("%d items could not be restored. %s", len(st.Errors), res.Message))
	}
	return res
}

// tapePacksFor returns the data packs (not in the mirror) a restore of
// includes (none: everything) from sn needs. For files the folder lists
// are walked and only the selected files counted (a superset: names are
// compared without case); other backups need all their blobs.
func tapePacksFor(ctx context.Context, r *repo.Repository, sn *repo.Snapshot, includes []string, mirror backend.Backend) ([]string, error) {
	var handles map[repo.BlobHandle]bool
	var err error
	if len(includes) == 0 || len(sn.Images) > 0 || len(sn.Guests) > 0 || sn.SQL != nil {
		handles, err = r.BlobsOf(ctx, []*repo.Snapshot{sn})
	} else {
		handles, err = selectedBlobs(ctx, r, sn, includes)
	}
	if err != nil {
		return nil, err
	}
	packs := map[string]bool{}
	for h := range handles {
		loc, ok := r.Index().Lookup(h)
		if !ok {
			return nil, fmt.Errorf("%s blob %s is not in the tape set's index", h.Type, h.ID.Short())
		}
		id := loc.Pack.String()
		packs["data/"+id[:2]+"/"+id] = true
	}
	var out []string
	for n := range packs {
		if _, err := mirror.Size(ctx, n); err == nil {
			continue // a pack of folder lists, in the mirror
		}
		out = append(out, n)
	}
	sort.Strings(out)
	return out, nil
}

// selectedBlobs returns the data blobs of the files at or below includes.
func selectedBlobs(ctx context.Context, r *repo.Repository, sn *repo.Snapshot, includes []string) (map[repo.BlobHandle]bool, error) {
	var incs [][]string
	for _, inc := range includes {
		comps, err := fsutil.ParseSnapshotPath(inc)
		if err != nil {
			return nil, err
		}
		incs = append(incs, comps)
	}
	out := map[repo.BlobHandle]bool{}
	match := func(p []string) (sel, desc bool) {
		for _, inc := range incs {
			same := true
			for i := range min(len(p), len(inc)) {
				if !strings.EqualFold(p[i], inc[i]) {
					same = false
					break
				}
			}
			if !same {
				continue
			}
			if len(p) >= len(inc) {
				return true, true
			}
			desc = true
		}
		return false, desc
	}
	var walk func(id repo.ID, prefix []string, all bool, depth int) error
	walk = func(id repo.ID, prefix []string, all bool, depth int) error {
		if depth > 4096 {
			return errors.New("folder tree too deep")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		t, err := r.LoadTree(ctx, id)
		if err != nil {
			return err
		}
		for _, n := range t.Nodes {
			p := append(prefix[:len(prefix):len(prefix)], n.Name)
			sel, desc := all, all
			if !all {
				sel, desc = match(p)
			}
			if sel {
				for _, c := range n.Content {
					out[repo.BlobHandle{Type: repo.DataBlob, ID: c}] = true
				}
			}
			if desc && n.Subtree != nil {
				if err := walk(*n.Subtree, p, sel, depth+1); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return out, walk(sn.Tree, nil, false, 0)
}

// tapeInventory lists the tapes of the target's library (or drive).
func (a *Agent) tapeInventory(ctx context.Context, run api.Run) api.RunResult {
	rs := run.Repository
	root, err := tapeRootChecked(rs)
	if err != nil {
		return failed(err)
	}
	a.pruneTapeFolder(run, rs, root)
	unlockDrive, err := a.lockTapeDrive(ctx, run, rs)
	if err != nil {
		return failed(err)
	}
	defer unlockDrive()
	media := tape.LoadMediaState(root)
	defer func() { _ = media.Save(root) }()
	inv := api.TapeInventory{Media: []api.TapeMedia{}}
	fail := func(err error) api.RunResult {
		inv.Error = err.Error()
		res := failed(err)
		res.Details = withDetail(nil, "tape_inventory", inv)
		return res
	}
	lib, closeDevices, err := a.tapeLibrary(run, rs, media)
	if err != nil {
		return fail(fmt.Errorf("tape: %w", err))
	}
	defer closeDevices()
	found, slots, loaded, err := lib.Scan()
	if err != nil {
		return fail(err)
	}
	inv.Changer, inv.Slots, inv.DriveLoaded = lib.Changer != nil, slots, loaded
	states := map[string]*tape.SetState{}
	for _, m := range found {
		tm := api.TapeMedia{Barcode: m.Barcode, Slot: m.Slot, InDrive: m.InDrive, Foreign: m.Foreign, Blank: m.Blank && m.Label == nil}
		if l := m.Label; l != nil {
			tm.Labeled, tm.UUID, tm.Pool, tm.SetID, tm.Seq = true, l.UUID, l.Pool, l.SetID, l.Seq
			if l.SetID != "" {
				st, ok := states[l.SetID]
				if !ok {
					st, _ = tape.LoadSetState(root, l.SetID)
					states[l.SetID] = st
				}
				if st != nil && l.Seq >= 1 && l.Seq <= len(st.Tapes) {
					tm.Full, tm.BytesWritten = st.Tapes[l.Seq-1].Full, st.Tapes[l.Seq-1].Bytes
				}
			}
		}
		inv.Media = append(inv.Media, tm)
	}
	res := api.RunResult{Status: api.StatusSuccess, Details: withDetail(nil, "tape_inventory", inv)}
	res.Message = fmt.Sprintf("%d tapes found", len(inv.Media))
	if inv.Changer {
		res.Message += fmt.Sprintf(" in %d slots and the drive", inv.Slots)
	}
	return res
}

// tapeLabel labels a blank tape for a pool (no set yet).
func (a *Agent) tapeLabel(ctx context.Context, run api.Run) api.RunResult {
	rs := run.Repository
	root, err := tapeRootChecked(rs)
	if err != nil {
		return failed(err)
	}
	pool := run.TapePool
	if pool == "" {
		pool = rs.TapePool
	}
	if !tape.ValidPool(pool) || !tape.ValidBarcode(run.TapeBarcode) {
		return failed(errors.New("bad pool name or barcode"))
	}
	unlockDrive, err := a.lockTapeDrive(ctx, run, rs)
	if err != nil {
		return failed(err)
	}
	defer unlockDrive()
	media := tape.LoadMediaState(root)
	defer func() { _ = media.Save(root) }()
	lib, closeDevices, err := a.tapeLibrary(run, rs, media)
	if err != nil {
		return failed(fmt.Errorf("tape: %w", err))
	}
	defer closeDevices()
	barcode := run.TapeBarcode
	if lib.Changer != nil && barcode != "" {
		if err := lib.LoadBarcode(ctx, barcode); err != nil {
			return failed(err)
		}
	}
	if st, err := lib.Drive.Status(); err != nil || !st.Online {
		return failed(errors.New("no tape in the drive: insert the tape to label"))
	}
	force := run.TapeForce
	if force {
		if err := checkTapeToOverwrite(lib, run); err != nil {
			return failed(err)
		}
	} else if run.TapeForeign {
		// The user confirmed overwriting data of another program: only a
		// tape without a BackupZit label (a BackupZit tape is recycled in
		// the console, so its restore points expire first).
		lb, _, err := tape.ReadLabel(lib.Drive)
		switch {
		case lb != nil:
			return failed(errors.New("the tape has a BackupZit label: it is not overwritten as a tape of another program; mark it recyclable on the Tapes page to reuse it"))
		case errors.Is(err, tape.ErrNotLabel):
			force = true
		case errors.Is(err, tape.ErrBlank):
		case err != nil:
			return failed(err)
		}
	}
	l, err := tape.LabelBlank(lib.Drive, pool, barcode, rs.TapeBlockSize, force)
	if err != nil {
		return failed(err)
	}
	if barcode != "" {
		media.Known[barcode] = tape.KnownTape{UUID: l.UUID, Pool: pool}
	}
	tm := api.TapeMedia{Barcode: barcode, UUID: l.UUID, Pool: pool, InDrive: true, Labeled: true}
	return api.RunResult{Status: api.StatusSuccess, Message: fmt.Sprintf("Tape %s labelled for pool %s", firstNonEmpty(barcode, short(l.UUID)), pool),
		Details: withDetail(nil, "tape_label", tm)}
}

// checkTapeToOverwrite makes sure the loaded tape is the one the console
// let a labeling overwrite (review H3): the tape whose label has the
// expected UUID, or, without one, the tape a changer loaded by its barcode
// when it carries no BackupZit label. A standalone drive holds whatever
// someone inserted: without a label to compare, nothing is overwritten.
func checkTapeToOverwrite(lib *tape.Library, run api.Run) error {
	lb, _, err := tape.ReadLabel(lib.Drive)
	name := firstNonEmpty(run.TapeBarcode, short(run.TapeExpectUUID))
	switch {
	case run.TapeExpectUUID != "":
		if lb == nil || lb.UUID != run.TapeExpectUUID {
			return fmt.Errorf("the tape in the drive is not the recyclable tape %s (its label is another one): not overwritten", name)
		}
		return nil
	case lib.Changer == nil:
		return fmt.Errorf("the tape in the drive cannot be told to be the recyclable tape %s (it has no BackupZit label to compare): not overwritten; erase it with the tape tools of the system, then label it", name)
	case run.TapeBarcode == "":
		return errors.New("no barcode of the tape to overwrite: not overwritten")
	case lb != nil:
		return fmt.Errorf("the tape %s carries a BackupZit label the console does not know as recyclable: not overwritten (run an inventory)", name)
	case errors.Is(err, tape.ErrNotLabel), errors.Is(err, tape.ErrBlank):
		return nil
	case err != nil:
		return fmt.Errorf("tape %s: %w", name, err)
	}
	return nil
}

func firstNonEmpty(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}

// tapeLocks serializes the runs that use one tape drive or library: two
// storage targets may use the same drive (one encrypted, one not; #124),
// and the drive serves one run at a time. The key is the changer when the
// drive is in a library (its runs move tapes), else the drive.
var tapeLocks sync.Map // string → chan struct{}

// lockTapeDrive waits until no other run uses the drive or library of rs.
func (a *Agent) lockTapeDrive(ctx context.Context, run api.Run, rs api.Repository) (func(), error) {
	key := rs.TapeChanger
	if key == "" {
		key = rs.TapeDrive
	}
	key = tape.DeviceKey(key)
	v, _ := tapeLocks.LoadOrStore(key, make(chan struct{}, 1))
	ch := v.(chan struct{})
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	default:
	}
	a.log.Info("tape: waiting for another run on the same drive", "run", run.ID, "device", key)
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
