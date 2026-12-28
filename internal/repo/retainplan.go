package repo

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
)

// The rules a job's retention follows, shared by the agent (retention
// after a backup, copy jobs) and the console (keep the newest backup when
// an agent is removed, 0.75 review S1), so both keep the same restore
// points.

// partTag is the part tag of sn: the proxy of a VMware backup split over
// several proxies ("" for every other backup).
func partTag(sn *Snapshot) string {
	for _, t := range sn.Tags {
		if strings.HasPrefix(t, "proxy:") {
			return t
		}
	}
	return ""
}

// Recovered tells whether sn was recovered from an interrupted backup and so
// holds only the folders that run finished. Copies made before 0.80 lost the
// tag; the folders it was made of (0.73 and newer) still tell.
func (sn *Snapshot) Recovered() bool {
	return slices.Contains(sn.Tags, RecoveredTags[0]) || len(sn.RecoveredTrees) > 0
}

// JobRetentionRemove selects the snapshots a policy removes (see
// RetentionRemove), for each part of a split VMware backup on its own:
// the parts back up different VMs, so one part's backups must never take
// the place of another's (keep 7 daily = 7 days of every part). The
// backups of a proxy that left the connection stay a group of their own.
//
// A restore point recovered from an interrupted backup holds only the
// folders that run finished: it never takes a slot of the policy, so it
// cannot push a complete backup out. The policy chooses among the
// complete ones, and a recovered point stays besides them until a
// complete backup newer than it exists; then it goes (0.73 review M2).
func JobRetentionRemove(sns []*Snapshot, p RetentionPolicy) []*Snapshot {
	var complete, recovered []*Snapshot
	for _, sn := range sns {
		if sn.Recovered() {
			recovered = append(recovered, sn)
		} else {
			complete = append(complete, sn)
		}
	}
	out := retentionRemoveComplete(complete, p)
	now := time.Now()
	for _, rec := range recovered {
		// One dated in the future is not known to be newer (L7).
		if slices.ContainsFunc(complete, func(sn *Snapshot) bool { return sn.Time.After(rec.Time) && !sn.inFuture(now) }) {
			out = append(out, rec)
		}
	}
	return out
}

// retentionRemoveComplete is JobRetentionRemove for complete backups.
func retentionRemoveComplete(sns []*Snapshot, p RetentionPolicy) []*Snapshot {
	groups := map[string][]*Snapshot{}
	var keys []string
	for _, sn := range sns {
		k := partTag(sn)
		if _, seen := groups[k]; !seen {
			keys = append(keys, k)
		}
		groups[k] = append(groups[k], sn)
	}
	if len(keys) <= 1 {
		return RetentionRemove(sns, p)
	}
	var out []*Snapshot
	for _, k := range keys {
		out = append(out, RetentionRemove(groups[k], p)...)
	}
	return out
}

// RetentionPlan returns the snapshots of a job (mine) that its policy
// removes, with the failing VMs whose newest good restore point is held
// and the newest clean image held (nil when none). Snapshots for which
// pinned returns true (e.g. one a VM runs from) are never removed; pinned
// may be nil. others are backups of the same job the policy does not deal
// with here (the other proxies of a split VMware backup): they tell which
// VMs failed or were not found, and which moved to another proxy.
func RetentionPlan(mine []*Snapshot, p RetentionPolicy, pinned func(*Snapshot) bool, others ...*Snapshot) (remove []*Snapshot, held []string, clean *Snapshot) {
	return RetentionPlanBy(mine, p, nil, pinned, others...)
}

// RetentionPlanBy is RetentionPlan with what the console knows about the
// backups (JobRetentionRemoveBy); o may be nil.
func RetentionPlanBy(mine []*Snapshot, p RetentionPolicy, o *Origins, pinned func(*Snapshot) bool, others ...*Snapshot) (remove []*Snapshot, held []string, clean *Snapshot) {
	return RetentionPlanLocked(mine, p, o, pinned, nil, others...)
}

// RetentionPlanLocked is RetentionPlanBy with locked restore points (locked,
// may be nil): they stay and take no place of the policy.
func RetentionPlanLocked(mine []*Snapshot, p RetentionPolicy, o *Origins, pinned, locked func(*Snapshot) bool, others ...*Snapshot) (remove []*Snapshot, held []string, clean *Snapshot) {
	free := mine
	if locked != nil {
		free = slices.DeleteFunc(slices.Clone(mine), locked)
	}
	for _, sn := range JobRetentionRemoveBy(free, p, o) {
		if pinned == nil || !pinned(sn) {
			remove = append(remove, sn)
		}
	}
	// A VM that failed in the newer runs keeps its newest good restore
	// point: the snapshots of those runs (kept because the other VMs were
	// backed up) fill the policy's slots and would push it out while the
	// VM keeps failing (0.70 review L4).
	remove, held = KeepLastGoodOfFailing(mine, remove, others...)
	// Image backups of a disk with bad sectors hold zeros where it could
	// not be read: they must not push the newest complete image out (#141).
	remove, clean = KeepNewestCleanImage(mine, remove)
	if o != nil {
		// The same among the confirmed backups alone: a forged one that claims to
		// hold a VM or a clean image must not end the protection of a real one.
		var real, realOthers []*Snapshot
		for _, sn := range mine {
			if o.confirmed(sn) {
				real = append(real, sn)
			}
		}
		for _, sn := range others {
			if o.confirmed(sn) {
				realOthers = append(realOthers, sn)
			}
		}
		var more []string
		remove, more = KeepLastGoodOfFailing(real, remove, realOthers...)
		held = append(held, more...)
		sort.Strings(held)
		held = slices.Compact(held)
		var c *Snapshot
		if remove, c = KeepNewestCleanImage(real, remove); clean == nil {
			clean = c
		}
	}
	return remove, held, clean
}

// KeepNewestCleanImage takes out of remove the newest image backup that
// was read completely while newer ones hold places the disk could not read
// (bad sectors, stored as zeros; #141), and returns it (nil when nothing
// was taken out). Without it, a disk that started failing would let its
// damaged backups fill the policy's slots and push the last complete one
// out.
func KeepNewestCleanImage(mine, remove []*Snapshot) ([]*Snapshot, *Snapshot) {
	var newest *Snapshot // newest image backup read completely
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

// KeepLastGoodOfFailing takes out of remove, for each VM that failed in
// snapshots newer than its newest good one, that newest good snapshot, and
// names those VMs. Snapshots record the VMs they hold (Guests) and those
// whose backup failed (Stats.Failed). A VM that is simply gone (deleted,
// renamed) is not "failed" and keeps the normal retention.
func KeepLastGoodOfFailing(mine, remove []*Snapshot, others ...*Snapshot) ([]*Snapshot, []string) {
	removing := map[ID]bool{}
	for _, sn := range remove {
		removing[sn.ID] = true
	}
	byTime := append(slices.Clone(mine), others...)
	sort.Slice(byTime, func(i, j int) bool { return byTime[i].Time.After(byTime[j].Time) })
	failedNewer := map[string]bool{}
	seen := map[string]bool{}
	protect := map[ID]bool{}
	var held []string
	for _, sn := range byTime {
		for _, p := range sn.parts() {
			// sn is the newest snapshot that holds it, unless one was seen; the
			// last key tells two VMs of one name apart.
			if seen[p.keys[len(p.keys)-1]] {
				continue
			}
			failed := slices.ContainsFunc(p.keys, func(k string) bool { return failedNewer[k] })
			for _, k := range p.keys {
				seen[k] = true
			}
			if failed && removing[sn.ID] {
				protect[sn.ID] = true
				held = append(held, p.name)
			}
		}
		for _, f := range append(slices.Clone(sn.Stats.Failed), sn.Stats.Missing...) {
			if !seen[f] {
				failedNewer[f] = true
			}
		}
	}
	if len(protect) == 0 {
		return remove, nil
	}
	var out []*Snapshot
	for _, sn := range remove {
		if !protect[sn.ID] {
			out = append(out, sn)
		}
	}
	sort.Strings(held)
	return out, slices.Compact(held)
}

// FailKey is how a guest is named in Stats.Failed: Proxmox records
// "VM 101 (web)" / "CT 105" (pve guestLabel), Hyper-V and VMware the plain
// VM name (0.72 review R1-1: matching Proxmox guests by name never held
// anything).
func FailKey(g Guest) string {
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
