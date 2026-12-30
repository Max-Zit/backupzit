package repo

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
)

// RetentionPolicy says which snapshots of one backup job to keep. A
// snapshot is kept if any rule selects it. Daily/weekly/monthly rules keep
// the newest snapshot of each of the most recent N days/weeks/months/years that
// have snapshots. The zero policy keeps everything.
type RetentionPolicy struct {
	KeepLast    int `json:"keep_last,omitempty"`
	KeepDaily   int `json:"keep_daily,omitempty"`
	KeepWeekly  int `json:"keep_weekly,omitempty"`
	KeepMonthly int `json:"keep_monthly,omitempty"`
	// KeepYearly (0.62, #77): the newest backup of each of the last N years
	// that have backups. Agents before 0.62 do not know it; the console sends
	// them no policy with it (nothing is removed until they are updated).
	KeepYearly int `json:"keep_yearly,omitempty"`
}

// Empty reports whether the policy keeps everything.
func (p RetentionPolicy) Empty() bool {
	return p.KeepLast <= 0 && p.KeepDaily <= 0 && p.KeepWeekly <= 0 && p.KeepMonthly <= 0 && p.KeepYearly <= 0
}

func (p RetentionPolicy) String() string {
	if p.Empty() {
		return "keep all backups"
	}
	var s []string
	add := func(n int, what string) {
		if n > 0 {
			s = append(s, fmt.Sprintf("%d %s", n, what))
		}
	}
	add(p.KeepLast, "most recent")
	add(p.KeepDaily, "daily")
	add(p.KeepWeekly, "weekly")
	add(p.KeepMonthly, "monthly")
	add(p.KeepYearly, "yearly")
	out := "keep " + s[0]
	for i := 1; i < len(s); i++ {
		if i == len(s)-1 {
			out += " and " + s[i]
		} else {
			out += ", " + s[i]
		}
	}
	return out
}

// ApplyPolicy splits snapshots into those to keep and those to remove.
// Times are bucketed in loc (the agent's local time).
//
// Snapshots dated in the future (written while a clock was wrong) get slots
// of their own until their date has come (L7): among the others they were
// the newest for ever and pushed every real backup out. This way nothing is
// removed that would have been kept with them in one list.
func ApplyPolicy(sns []*Snapshot, p RetentionPolicy, loc *time.Location) (keep, remove []*Snapshot) {
	if p.Empty() {
		return sns, nil
	}
	now := time.Now()
	var past, future []*Snapshot
	for _, sn := range sns {
		if sn.inFuture(now) {
			future = append(future, sn)
		} else {
			past = append(past, sn)
		}
	}
	if len(future) == 0 || len(past) == 0 {
		return applyPolicy(sns, p, loc)
	}
	keep, remove = applyPolicy(future, p, loc)
	k, rm := applyPolicy(past, p, loc)
	return append(keep, k...), append(remove, rm...)
}

// futureMargin: a snapshot dated less than this ahead only comes from
// clocks or time zones that differ a little.
const futureMargin = 24 * time.Hour

func (sn *Snapshot) inFuture(now time.Time) bool { return sn.Time.After(now.Add(futureMargin)) }

// applyPolicy is ApplyPolicy for snapshots taken as they are dated.
func applyPolicy(sns []*Snapshot, p RetentionPolicy, loc *time.Location) (keep, remove []*Snapshot) {
	sorted := append([]*Snapshot(nil), sns...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Time.After(sorted[j].Time) }) // newest first

	kept := map[*Snapshot]bool{}
	for i := 0; i < p.KeepLast && i < len(sorted); i++ {
		kept[sorted[i]] = true
	}
	bucketRule := func(n int, bucket func(time.Time) string) {
		seen := map[string]bool{}
		for _, sn := range sorted {
			if len(seen) >= n {
				return
			}
			b := bucket(sn.Time.In(loc))
			if !seen[b] {
				seen[b] = true
				kept[sn] = true
			}
		}
	}
	bucketRule(p.KeepDaily, func(t time.Time) string { return t.Format("2006-01-02") })
	bucketRule(p.KeepWeekly, func(t time.Time) string { y, w := t.ISOWeek(); return fmt.Sprintf("%d-%02d", y, w) })
	bucketRule(p.KeepMonthly, func(t time.Time) string { return t.Format("2006-01") })
	bucketRule(p.KeepYearly, func(t time.Time) string { return t.Format("2006") })

	for _, sn := range sorted {
		if kept[sn] {
			keep = append(keep, sn)
		} else {
			remove = append(remove, sn)
		}
	}
	return keep, remove
}

// RemoveSnapshot deletes a snapshot. Its data is freed by Prune.
func (r *Repository) RemoveSnapshot(ctx context.Context, id ID) error {
	name := "snapshots/" + id.String()
	err := r.be.Remove(ctx, name)
	if err == nil || errors.Is(err, backend.ErrNotFound) {
		r.snapshotGone(name)
	}
	return err
}

// RemoveSnapshotOrGone is RemoveSnapshot for which a snapshot that is gone
// already counts as removed: not on immutable storage, where that is an alarm
// (#99), and not when the whole repository is away (a share or disk that was
// disconnected), where every snapshot looks gone.
func (r *Repository) RemoveSnapshotOrGone(ctx context.Context, id ID, immutable bool) error {
	err := r.RemoveSnapshot(ctx, id)
	if !errors.Is(err, backend.ErrNotFound) || immutable {
		return err
	}
	if _, cerr := r.be.Size(ctx, "config"); cerr != nil {
		return fmt.Errorf("%w: %w", errNoRepository, cerr)
	}
	return nil
}

// RetentionRemove selects the snapshots a policy removes. For SQL Server
// jobs the policy counts full backups only; transaction log backups are
// kept as long as they belong to a kept full backup (point-in-time
// restores need the full backup and every log after it).
func RetentionRemove(sns []*Snapshot, p RetentionPolicy) []*Snapshot {
	var fulls, logs []*Snapshot
	for _, sn := range sns {
		if sn.SQL != nil && sn.SQL.Kind == "log" {
			logs = append(logs, sn)
		} else {
			fulls = append(fulls, sn)
		}
	}
	keep, remove := ApplyPolicy(fulls, p, time.Local)
	if len(logs) == 0 {
		return remove
	}
	var oldest time.Time
	for _, sn := range keep {
		if oldest.IsZero() || sn.Time.Before(oldest) {
			oldest = sn.Time
		}
	}
	for _, sn := range logs {
		if !oldest.IsZero() && sn.Time.Before(oldest) {
			remove = append(remove, sn)
		}
	}
	return remove
}
