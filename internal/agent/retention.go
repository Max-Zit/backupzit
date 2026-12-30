package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/anomaly"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/runinfo"
)

// lockWait bounds how long a run waits for a conflicting repository lock
// (e.g. a prune started by the same agent on another job).
const lockWait = 30 * time.Minute

func jobTag(id int64) string { return fmt.Sprintf("job:%d", id) }

func hasTag(sn *repo.Snapshot, tag string) bool {
	for _, t := range sn.Tags {
		if t == tag {
			return true
		}
	}
	return false
}

// partPrefix starts the tag of a part of a split VMware backup.
const partPrefix = "proxy:"

// partOf is the part tag of sn: the proxy of a VMware backup split over
// several proxies ("" for every other backup).
func partOf(sn *repo.Snapshot) string {
	for _, t := range sn.Tags {
		if strings.HasPrefix(t, partPrefix) {
			return t
		}
	}
	return ""
}

// ownSnapshot tells whether retention of this run deals with sn: a
// snapshot of the run's job and, for a part of a split VMware backup, of
// that part, never one the console recorded as imported (G3).
func ownSnapshot(sn *repo.Snapshot, run api.Run) bool {
	return ownFilter(run)(sn)
}

// ownFilter is ownSnapshot for many snapshots: the set of imported
// backups is built once.
func ownFilter(run api.Run) func(*repo.Snapshot) bool {
	tag, foreign := jobTag(run.JobID), foreignFilter(run)
	return func(sn *repo.Snapshot) bool {
		return hasTag(sn, tag) && inPart(sn, run) && !foreign(sn)
	}
}

// splitParts splits the backups of the run's job into those the run deals
// with (ownFilter) and those of the other parts of a split backup.
func splitParts(sns []*repo.Snapshot, run api.Run) (mine, others []*repo.Snapshot) {
	tag, foreign := jobTag(run.JobID), foreignFilter(run)
	for _, sn := range sns {
		switch {
		case !hasTag(sn, tag) || foreign(sn):
		case inPart(sn, run):
			mine = append(mine, sn)
		default:
			others = append(others, sn)
		}
	}
	return mine, others
}

// foreignFilter reports the backups the console recorded as imported in
// the run's repository (G3): found on storage and made by another console,
// they may carry a tag job:N of that console that a job of this console
// has as well. They are never the job's own: its retention never removes
// them and a new backup never builds on them. An older console sends
// none, and every snapshot counts as before.
func foreignFilter(run api.Run) func(*repo.Snapshot) bool {
	if len(run.ForeignSnapshots) == 0 {
		return func(*repo.Snapshot) bool { return false }
	}
	set := make(map[string]bool, len(run.ForeignSnapshots))
	for _, id := range run.ForeignSnapshots {
		set[id] = true
	}
	return func(sn *repo.Snapshot) bool { return set[sn.ID.String()] }
}

// inPart tells whether sn belongs to the run's part (a run without a part
// takes all). Copies of a split backup run per part too.
func inPart(sn *repo.Snapshot, run api.Run) bool {
	return run.Part == "" || partOf(sn) == run.Part
}

// applyRetention removes snapshots of the run's job that the policy no
// longer keeps and frees their data. It returns the removed snapshot IDs
// and a summary for the run message. Failures here do not fail the
// backup that just succeeded: they are reported as text, and the run ends
// with a warning (0.58: also when the repository could not be listed or
// locked, so a retention that never runs does not go unnoticed).
func (a *Agent) applyRetention(ctx context.Context, r *repo.Repository, run api.Run) (forgotten []string, note string, warn bool) {
	if run.Retention == nil || run.Retention.Empty() || run.JobID == 0 {
		return nil, "", false
	}
	plan := func() (remove []*repo.Snapshot, note string, err error) {
		sns, err := r.ListSnapshots(ctx)
		if err != nil {
			return nil, "", err
		}
		mine, others := splitParts(sns, run)
		remove, held, clean := retentionPlan(mine, run, others...)
		var notes []string
		if len(held) > 0 {
			notes = append(notes, "kept the newest restore point of "+strings.Join(held, ", ")+": its newer backups failed or do not have it")
		}
		if clean != nil {
			notes = append(notes, "kept the newest image backup read without errors ("+clean.Time.Local().Format("2006-01-02 15:04")+"): newer ones have places the disk could not read")
		}
		return remove, strings.Join(notes, "; "), nil
	}
	remove, note, err := plan()
	if err != nil {
		return nil, "retention skipped: " + err.Error(), true
	}
	if len(remove) == 0 {
		return nil, note, false
	}

	lock, err := r.Lock(ctx, true, lockWait)
	if err != nil {
		return nil, "retention skipped: " + err.Error(), true
	}
	defer lock.Unlock()
	// A VM may have been started from one of them, or somebody may have locked
	// one, since this run was handed out.
	now, err := a.keepNow(ctx, run)
	if err != nil {
		return nil, "retention skipped: " + err.Error(), true
	}
	run.KeepSnapshots = append(slices.Clip(run.KeepSnapshots), now.KeepSnapshots...)
	run.LockedSnapshots = append(slices.Clip(run.LockedSnapshots), now.LockedSnapshots...)
	// From a new list: while this run waited for the lock, somebody else may
	// have removed backups, and then others are the newest ones to keep.
	if remove, note, err = plan(); err != nil {
		return nil, "retention skipped: " + err.Error(), true
	}
	if len(remove) == 0 {
		return nil, note, false
	}
	// The lock refreshed the index: while a file of it is damaged, which
	// backups lost data is not known until repair has read every pack, so
	// older restore points are kept (and prune refuses anyway).
	if bad := r.DamagedIndexFiles(); len(bad) > 0 {
		return nil, fmt.Sprintf("retention skipped: the repository has %s; older restore points are kept until repair has run", count(len(bad), "damaged index file", "damaged index files")), true
	}
	url, immutable := removedURL(run.Repository.URL), backend.ImmutableLocation(run.Repository.URL, run.Repository.S3LockDays)
	for _, sn := range remove {
		err := r.RemoveSnapshot(ctx, sn.ID)
		if errors.Is(err, backend.ErrNotFound) && !immutable {
			err = nil // gone already (immutable storage: an alarm, #99)
		}
		if err != nil {
			return forgotten, "retention stopped: " + err.Error(), true
		}
		forgotten = append(forgotten, sn.ID.String())
		a.noteRemoved(url, sn.ID.String())
	}
	hiddenBefore := backend.HiddenKept(r.Backend())
	st, err := r.Prune(ctx, repo.PruneOptions{Progress: func(m string) { a.log.Info("prune", "run", run.ID, "msg", m) }})
	if err != nil {
		return forgotten, fmt.Sprintf("removed %s; freeing space failed: %v", count(len(forgotten), "old backup", "old backups"), err), true
	}
	freed := backend.FreedText(run.Repository.URL, run.Repository.S3LockDays, humanSize(st.BytesFreed))
	if hidden := backend.HiddenKept(r.Backend()) - hiddenBefore; hidden > 0 && !backend.ImmutableLocation(run.Repository.URL, run.Repository.S3LockDays) {
		// S3 with Object Lock (no default retention) kept versions: only
		// delete markers were added, the space stays (as automatic prune).
		// Packs only, and not every pack need be hidden (0.73 review L4).
		freed = fmt.Sprintf("%s of data removed from the repository; %d of %s only hidden behind a delete marker: the storage keeps their old versions (Object Lock), so their space stays in use until the storage's retention or lifecycle lets them go, then Free hidden versions on the storage page deletes them",
			humanSize(st.BytesFreed), min(hidden, st.PacksDeleted), count(st.PacksDeleted, "pack", "packs"))
	}
	msg := fmt.Sprintf("removed %s, %s", count(len(forgotten), "old backup", "old backups"), freed)
	if note != "" {
		msg += "; " + note
	}
	if st.PacksSkipped > 0 {
		return forgotten, msg + fmt.Sprintf("; %s could not be read and stay as they are, the next run tries again (%s)", count(st.PacksSkipped, "pack", "packs"), st.SkipReason), true
	}
	return forgotten, msg, false
}

// keepNow asks the console, with the repository locked, which backups must
// stay now. Without an answer nothing may be removed. A console from before
// 0.84 does not know the question; what it said with the run counts then.
func (a *Agent) keepNow(ctx context.Context, run api.Run) (out api.KeepReply, err error) {
	if a.client == nil || a.client.http == nil { // tests
		return out, nil
	}
	for try := range 3 {
		if try > 0 {
			select {
			case <-ctx.Done():
				return out, ctx.Err()
			case <-time.After(keepRetry):
			}
		}
		if err = a.client.post(ctx, fmt.Sprintf("%s%d%s", api.PathRunsPrefix, run.ID, api.PathRunKeep), struct{}{}, &out, true); err == nil {
			if out.Hold {
				return out, errors.New("the console paused it while this backup ran")
			}
			return out, nil
		}
		if e := httpStatusError(0); errors.As(err, &e) && (e == http.StatusNotFound || e == http.StatusMethodNotAllowed) {
			return out, nil
		}
	}
	return out, fmt.Errorf("the console did not say which backups must stay: %w", err)
}

var keepRetry = 10 * time.Second // a variable for the tests

func humanSize(b uint64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := uint64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}

// withRetention runs retention after a successful backup and merges its
// outcome into the result.
func (a *Agent) withRetention(ctx context.Context, r *repo.Repository, run api.Run, res api.RunResult) api.RunResult {
	if res.Status == api.StatusFailed {
		return res
	}
	// A backup that looks like ransomware or mass deletion removes no older
	// backup (B5): the console flags it after the run, too late to stop the
	// retention of this very run. Locks are still extended, for every
	// backup of the job.
	if run.Retention != nil && len(run.RecentStats) >= anomaly.MinHistory && anomaly.Checked(run.Kind) {
		var cur repo.SnapshotStats
		if json.Unmarshal(res.Stats, &cur) == nil {
			// A job that backs up more than before (#111) expects new data.
			grew := run.ScopeGrew || anomaly.NewGuests(run.KnownGuests, runinfo.GuestKeys(res.Details))
			if reasons := anomaly.DetectWith(run.Kind, cur, run.RecentStats, anomaly.Options{ScopeGrew: grew, UsualBytes: run.UsualBytes}); len(reasons) > 0 {
				a.log.Warn("suspicious backup: retention skipped", "run", run.ID, "why", strings.Join(reasons, "; "))
				run.Retention = nil
				run.AutoPrune = false // nothing is deleted after it
				res.Message = strings.TrimSpace(strings.TrimSuffix(res.Message, ".") + ". Retention skipped: this backup looks suspicious (" + strings.Join(reasons, "; ") + ")")
			}
		}
	}
	run = withOwnOrigin(run, res.SnapshotID)
	if err := a.keepImmutable(ctx, r, run, res.SnapshotID); err != nil {
		a.log.Warn("extend immutability", "run", run.ID, "err", err)
		res.Status = api.StatusWarning
		res.Message = strings.TrimSpace(res.Message + " Could not extend immutability of reused data: " + err.Error())
	}
	if backend.SMBUnsigned(r.Backend()) {
		if res.Message != "" {
			res.Message = strings.TrimSuffix(res.Message, ".") + ". "
		}
		res.Message += "The SMB server does not sign the connection (it logs the account in as a guest, or cannot sign): use a user that exists on the server"
	}
	// A backup that ran on an index rebuilt from pack headers works, but the
	// repository needs repair; prune refuses until then.
	if bad := r.DamagedIndexFiles(); len(bad) > 0 {
		res.Status = api.StatusWarning
		res.Message = strings.TrimSpace(res.Message + " " + fmt.Sprintf("The repository has %s; run repair (new data was stored again instead of reusing recovered packs).", count(len(bad), "damaged index file", "damaged index files")))
	}
	// The backup just written is always kept (0.71 S1): with the agent's
	// clock far behind, its time makes it the oldest, and the policy would
	// remove it right away.
	if res.SnapshotID != "" {
		run.KeepSnapshots = append(slices.Clip(run.KeepSnapshots), res.SnapshotID)
	}
	forgotten, msg, warn := a.applyRetention(ctx, r, run)
	res.Forgotten = forgotten
	if warn && res.Status == api.StatusSuccess {
		res.Status = api.StatusWarning
	}
	// What an earlier failed backup left (0.72, idea from gtawelt #143).
	if note, failed := a.autoPrune(ctx, r, run, len(forgotten) > 0 && !warn); note != "" {
		if msg != "" {
			msg += "; "
		}
		msg += note
		if failed && res.Status == api.StatusSuccess {
			res.Status = api.StatusWarning
		}
	}
	if msg != "" {
		if res.Message != "" {
			// One full stop between the two, also after a message that
			// ends with one already.
			res.Message = strings.TrimSuffix(res.Message, ".") + ". "
		}
		res.Message += msg
	}
	// Storage usage for the console's charts and forecast.
	res.RepoBytes = r.Index().StoredBytes()
	if u, ok := backend.UsageOf(ctx, r.Backend()); ok {
		res.StorageTotal, res.StorageFree = u.Total, u.Free
	}
	return res
}

// keepImmutable extends the object lock of all data that the job's restore
// points still need (no-op on storage without object lock): the new
// snapshot and every older snapshot of the job that the retention policy
// keeps. Extending only the new snapshot would let data used only by older
// kept snapshots (e.g. monthly ones) lose its lock after the lock period
// although the policy still keeps them. Backends extend only locks that end
// within the lock period, so data locked far enough ahead costs one check.
func (a *Agent) keepImmutable(ctx context.Context, r *repo.Repository, run api.Run, snapshotID string) error {
	if ret, ok := r.Backend().(backend.Retainer); !ok || ret.LockDays() <= 0 {
		return nil
	}
	lock, err := r.Lock(ctx, false, lockWait)
	if err != nil {
		return err
	}
	defer lock.Unlock()
	var mine, others []*repo.Snapshot
	if run.JobID != 0 {
		all, err := r.ListSnapshots(ctx)
		if err != nil {
			return err
		}
		mine, others = splitParts(all, run)
	}
	sns, err := keepSet(mine, run, snapshotID, func() (*repo.Snapshot, error) { return r.LoadSnapshot(ctx, snapshotID) }, others...)
	if err != nil || len(sns) == 0 {
		return err
	}
	// The console shows "Extending object locks N / M" instead of a silent
	// 100 % (a large repository on a slow provider takes a while, #38).
	kctx := repo.WithKeepProgress(ctx, func(done, total int) {
		a.progressStage(ctx, "locks", uint64(done), uint64(total)) // #nosec G115 -- counts, not negative
	})
	// Before the locks: reading the kept backups, which took longer than
	// the locks themselves on a slow provider (#38).
	kctx = repo.WithWalkProgress(kctx, func(read int) {
		a.progressStage(ctx, "locks-read", uint64(read), 0) // #nosec G115 -- a count, not negative
	})
	kctx = repo.WithKeepLog(kctx, func(msg string, kv ...any) {
		a.log.Info(msg, append([]any{"run", run.ID}, kv...)...)
	})
	n, err := r.KeepImmutable(kctx, sns...)
	a.progressStage(ctx, "", 0, 0)
	if n > 0 {
		a.log.Info("extended immutability", "run", run.ID, "snapshots", len(sns), "objects", n)
	}
	return err
}

// keepSet returns the snapshots whose data must stay locked: those of the
// job (mine) that its retention policy keeps, all of them without a policy,
// plus the snapshot just written (snapshotID, read with load when it is not
// among mine). Snapshots a VM runs from (run.KeepSnapshots) are always kept.
func keepSet(mine []*repo.Snapshot, run api.Run, snapshotID string, load func() (*repo.Snapshot, error), others ...*repo.Snapshot) ([]*repo.Snapshot, error) {
	drop := map[repo.ID]bool{}
	if run.Retention != nil && !run.Retention.Empty() {
		// The same set applyRetention removes: a restore point it keeps
		// for a failing VM or as the newest clean image keeps its lock
		// too (0.72 review R1-6).
		remove, _, _ := retentionPlan(mine, run, others...)
		for _, sn := range remove {
			drop[sn.ID] = true
		}
	}
	pinned := map[string]bool{snapshotID: snapshotID != ""}
	for _, id := range run.KeepSnapshots {
		pinned[id] = true
	}
	var out []*repo.Snapshot
	found := snapshotID == ""
	for _, sn := range mine {
		id := sn.ID.String()
		if id == snapshotID {
			found = true
		}
		if pinned[id] || !drop[sn.ID] {
			out = append(out, sn)
		}
	}
	if !found {
		sn, err := load()
		if err != nil {
			return nil, err
		}
		out = append(out, sn)
	}
	return out, nil
}

// retentionPlan returns the snapshots of the job (mine) that retention
// removes, with the failing VMs whose newest good restore point is held
// and the newest clean image held (nil when none). run.Retention must be
// set. The rules live in repo (repo.RetentionPlan): the console applies
// the same ones when an agent is removed with its newest backups kept.
func retentionPlan(mine []*repo.Snapshot, run api.Run, others ...*repo.Snapshot) (remove []*repo.Snapshot, held []string, clean *repo.Snapshot) {
	// Never remove a backup a VM currently runs from (instant recovery).
	keep := map[string]bool{}
	for _, id := range run.KeepSnapshots {
		keep[id] = true
	}
	locked := map[string]bool{}
	for _, id := range run.LockedSnapshots {
		locked[id] = true
	}
	return repo.RetentionPlanLocked(mine, *run.Retention, runOrigins(run), func(sn *repo.Snapshot) bool { return keep[sn.ID.String()] },
		func(sn *repo.Snapshot) bool { return locked[sn.ID.String()] }, others...)
}

// runOrigins is what the console knows about the backups in the repository the
// run writes; nil when it sent nothing (an older console, the first backup).
func runOrigins(run api.Run) *repo.Origins {
	if len(run.Origins) == 0 {
		return nil
	}
	o := repo.NewOrigins(run.Origins)
	if run.Kind == api.KindCopy {
		return o.Copies()
	}
	return o
}

// withOwnOrigin adds the backup the run just wrote: the console records it
// only when the run ends.
func withOwnOrigin(run api.Run, snapshotID string) api.Run {
	if len(run.Origins) == 0 || snapshotID == "" || run.Kind == api.KindCopy {
		return run
	}
	run.Origins = append(slices.Clip(run.Origins), repo.Origin{ID: snapshotID, To: math.MaxInt32, Local: run.StartedLocally})
	return run
}

// retentionRemove selects the snapshots a policy removes, each part of a
// split VMware backup on its own, recovered points without a slot
// (repo.JobRetentionRemove).
func retentionRemove(sns []*repo.Snapshot, p repo.RetentionPolicy) []*repo.Snapshot {
	return repo.JobRetentionRemove(sns, p)
}

// keepNewestCleanImage is repo.KeepNewestCleanImage (#141).
func keepNewestCleanImage(mine, remove []*repo.Snapshot) ([]*repo.Snapshot, *repo.Snapshot) {
	return repo.KeepNewestCleanImage(mine, remove)
}

// keepLastGoodOfFailing is repo.KeepLastGoodOfFailing (0.70 review L4).
func keepLastGoodOfFailing(mine, remove []*repo.Snapshot) ([]*repo.Snapshot, []string) {
	return repo.KeepLastGoodOfFailing(mine, remove)
}
