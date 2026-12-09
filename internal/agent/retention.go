package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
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
// that part.
func ownSnapshot(sn *repo.Snapshot, run api.Run) bool {
	return hasTag(sn, jobTag(run.JobID)) && inPart(sn, run)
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
	sns, err := r.ListSnapshots(ctx)
	if err != nil {
		return nil, "retention skipped: " + err.Error(), true
	}
	var mine []*repo.Snapshot
	for _, sn := range sns {
		if ownSnapshot(sn, run) {
			mine = append(mine, sn)
		}
	}
	remove, held, clean := retentionPlan(mine, run)
	if len(held) > 0 {
		note = "kept the newest restore point of " + strings.Join(held, ", ") + ": its newer backups failed"
	}
	if clean != nil {
		n := "kept the newest image backup read without errors (" + clean.Time.Local().Format("2006-01-02 15:04") + "): newer ones have places the disk could not read"
		if note != "" {
			note += "; " + n
		} else {
			note = n
		}
	}
	if len(remove) == 0 {
		return nil, note, false
	}

	lock, err := r.Lock(ctx, true, lockWait)
	if err != nil {
		return nil, "retention skipped: " + err.Error(), true
	}
	defer lock.Unlock()
	// The lock refreshed the index: while a file of it is damaged, which
	// backups lost data is not known until repair has read every pack, so
	// older restore points are kept (and prune refuses anyway).
	if bad := r.DamagedIndexFiles(); len(bad) > 0 {
		return nil, fmt.Sprintf("retention skipped: the repository has %s; older restore points are kept until repair has run", count(len(bad), "damaged index file", "damaged index files")), true
	}
	for _, sn := range remove {
		if err := r.RemoveSnapshot(ctx, sn.ID); err != nil {
			return forgotten, "retention stopped: " + err.Error(), true
		}
		forgotten = append(forgotten, sn.ID.String())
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
			if reasons := anomaly.DetectWith(run.Kind, cur, run.RecentStats, anomaly.Options{ScopeGrew: grew}); len(reasons) > 0 {
				a.log.Warn("suspicious backup: retention skipped", "run", run.ID, "why", strings.Join(reasons, "; "))
				run.Retention = nil
				run.AutoPrune = false // nothing is deleted after it
				res.Message = strings.TrimSpace(strings.TrimSuffix(res.Message, ".") + ". Retention skipped: this backup looks suspicious (" + strings.Join(reasons, "; ") + ")")
			}
		}
	}
	if err := a.keepImmutable(ctx, r, run, res.SnapshotID); err != nil {
		a.log.Warn("extend immutability", "run", run.ID, "err", err)
		res.Status = api.StatusWarning
		res.Message = strings.TrimSpace(res.Message + " Could not extend immutability of reused data: " + err.Error())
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
	var mine []*repo.Snapshot
	if run.JobID != 0 {
		all, err := r.ListSnapshots(ctx)
		if err != nil {
			return err
		}
		for _, sn := range all {
			if ownSnapshot(sn, run) {
				mine = append(mine, sn)
			}
		}
	}
	sns, err := keepSet(mine, run, snapshotID, func() (*repo.Snapshot, error) { return r.LoadSnapshot(ctx, snapshotID) })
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
func keepSet(mine []*repo.Snapshot, run api.Run, snapshotID string, load func() (*repo.Snapshot, error)) ([]*repo.Snapshot, error) {
	drop := map[repo.ID]bool{}
	if run.Retention != nil && !run.Retention.Empty() {
		// The same set applyRetention removes: a restore point it keeps
		// for a failing VM or as the newest clean image keeps its lock
		// too (0.72 review R1-6).
		remove, _, _ := retentionPlan(mine, run)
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
// set.
func retentionPlan(mine []*repo.Snapshot, run api.Run) (remove []*repo.Snapshot, held []string, clean *repo.Snapshot) {
	all := retentionRemove(mine, *run.Retention)
	// Never remove a backup a VM currently runs from (instant recovery).
	keep := map[string]bool{}
	for _, id := range run.KeepSnapshots {
		keep[id] = true
	}
	for _, sn := range all {
		if !keep[sn.ID.String()] {
			remove = append(remove, sn)
		}
	}
	// A VM that failed in the newer runs keeps its newest good restore
	// point: the snapshots of those runs (kept because the other VMs were
	// backed up) fill the policy's slots and would push it out while the
	// VM keeps failing (0.70 review L4).
	remove, held = keepLastGoodOfFailing(mine, remove)
	// Image backups of a disk with bad sectors hold zeros where it could
	// not be read: they must not push the newest complete image out (#141).
	remove, clean = keepNewestCleanImage(mine, remove)
	return remove, held, clean
}

// retentionRemove selects the snapshots a policy removes (see
// repo.RetentionRemove), for each part of a split VMware backup on its
// own: the parts back up different VMs, so one part's backups must never
// take the place of another's (keep 7 daily = 7 days of every part). The
// backups of a proxy that left the connection stay a group of their own.
//
// A restore point recovered from an interrupted backup holds only the
// folders that run finished: it never takes a slot of the policy, so it
// cannot push a complete backup out. The policy chooses among the
// complete ones, and a recovered point stays besides them until a
// complete backup newer than it exists; then it goes (0.73 review M2).
func retentionRemove(sns []*repo.Snapshot, p repo.RetentionPolicy) []*repo.Snapshot {
	var complete, recovered []*repo.Snapshot
	for _, sn := range sns {
		if hasTag(sn, repo.RecoveredTags[0]) {
			recovered = append(recovered, sn)
		} else {
			complete = append(complete, sn)
		}
	}
	out := retentionRemoveComplete(complete, p)
	for _, rec := range recovered {
		if slices.ContainsFunc(complete, func(sn *repo.Snapshot) bool { return sn.Time.After(rec.Time) }) {
			out = append(out, rec)
		}
	}
	return out
}

// retentionRemoveComplete is retentionRemove for complete backups.
func retentionRemoveComplete(sns []*repo.Snapshot, p repo.RetentionPolicy) []*repo.Snapshot {
	groups := map[string][]*repo.Snapshot{}
	var keys []string
	for _, sn := range sns {
		k := partOf(sn)
		if _, seen := groups[k]; !seen {
			keys = append(keys, k)
		}
		groups[k] = append(groups[k], sn)
	}
	if len(keys) <= 1 {
		return repo.RetentionRemove(sns, p)
	}
	var out []*repo.Snapshot
	for _, k := range keys {
		out = append(out, repo.RetentionRemove(groups[k], p)...)
	}
	return out
}

// keepNewestCleanImage takes out of remove the newest image backup that
// was read completely while newer ones hold places the disk could not read
// (bad sectors, stored as zeros; #141), and returns it (nil when nothing
// was taken out). Without it, a disk that started failing would let its
// damaged backups fill the policy's slots and push the last complete one
// out.
func keepNewestCleanImage(mine, remove []*repo.Snapshot) ([]*repo.Snapshot, *repo.Snapshot) {
	var newest *repo.Snapshot // newest image backup read completely
	damagedNewer := false
	for _, sn := range mine {
		if len(sn.Images) == 0 || sn.UnreadableBytes() > 0 {
			continue
		}
		if newest == nil || sn.Time.After(newest.Time) {
			newest = sn
		}
	}
	if newest == nil {
		return remove, nil
	}
	for _, sn := range mine {
		if sn.UnreadableBytes() > 0 && sn.Time.After(newest.Time) {
			damagedNewer = true
		}
	}
	i := slices.Index(remove, newest)
	if !damagedNewer || i < 0 {
		return remove, nil
	}
	return slices.Delete(slices.Clone(remove), i, i+1), newest
}

// keepLastGoodOfFailing takes out of remove, for each VM that failed in
// snapshots newer than its newest good one, that newest good snapshot, and
// names those VMs. Snapshots record the VMs they hold (Guests) and those
// whose backup failed (Stats.Failed). A VM that is simply gone (deleted,
// renamed) is not "failed" and keeps the normal retention.
func keepLastGoodOfFailing(mine, remove []*repo.Snapshot) ([]*repo.Snapshot, []string) {
	removing := map[repo.ID]bool{}
	for _, sn := range remove {
		removing[sn.ID] = true
	}
	byTime := append([]*repo.Snapshot(nil), mine...)
	sort.Slice(byTime, func(i, j int) bool { return byTime[i].Time.After(byTime[j].Time) })
	failedNewer := map[string]bool{}
	seen := map[string]bool{}
	protect := map[repo.ID]bool{}
	var held []string
	for _, sn := range byTime {
		for _, g := range sn.Guests {
			k := failKey(g)
			if k == "" || seen[k] {
				continue
			}
			seen[k] = true // sn is the newest snapshot that holds g
			if failedNewer[k] && removing[sn.ID] {
				protect[sn.ID] = true
				held = append(held, k)
			}
		}
		for _, f := range sn.Stats.Failed {
			if !seen[f] {
				failedNewer[f] = true
			}
		}
	}
	if len(protect) == 0 {
		return remove, nil
	}
	var out []*repo.Snapshot
	for _, sn := range remove {
		if !protect[sn.ID] {
			out = append(out, sn)
		}
	}
	sort.Strings(held)
	return out, slices.Compact(held)
}

// failKey is how a guest is named in Stats.Failed: Proxmox records
// "VM 101 (web)" / "CT 105" (pve guestLabel), Hyper-V and VMware the plain
// VM name (0.72 review R1-1: matching Proxmox guests by name never held
// anything).
func failKey(g repo.Guest) string {
	if g.Platform != "proxmox" {
		return g.Name
	}
	kind := "VM"
	if g.Type == "lxc" {
		kind = "CT"
	}
	if g.Name != "" {
		return fmt.Sprintf("%s %d (%s)", kind, g.VMID, g.Name)
	}
	return fmt.Sprintf("%s %d", kind, g.VMID)
}
