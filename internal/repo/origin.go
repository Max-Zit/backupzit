package repo

import (
	"slices"
	"sort"
	"strings"
	"time"
)

// What the console knows about a job's backups (0.83). The snapshot itself is
// written by the agent: one taken over by an attacker can give it any date, or
// add snapshots no run made, and retention then removed the real backups to
// make room, in the off-site copy too. The console's own runs tell which
// backups are real, when they were made and who started them.

// Origin is what the console recorded about one backup.
type Origin struct {
	// ID is the snapshot ID the backup's run reported.
	ID string `json:"id"`
	// From and To (Unix seconds) are when that run started and ended.
	From int64 `json:"from,omitempty"`
	To   int64 `json:"to,omitempty"`
	// Local: started on the computer itself ("Back up now" of its tray app).
	Local bool `json:"local,omitempty"`
	// Recovered: made from what an interrupted run left; it carries that
	// run's time.
	Recovered bool `json:"recovered,omitempty"`
}

// originMargin is how far a snapshot's date may lie outside its run: the
// agent's clock and the console's differ a little.
const originMargin = time.Hour

// LocalKept is how many backups started on the computer retention keeps at
// most besides the others.
const LocalKept = 4

// Origins looks up the origin of snapshots. A nil *Origins (an older
// console) knows nothing, and the rules are those of before.
type Origins struct {
	byID map[string][]Origin
	// copies: the snapshots are copies, known by the backup they were made
	// from. Only for a repository that a copy job writes: elsewhere the agent
	// that wrote the snapshot chose its tags.
	copies bool
}

// NewOrigins are the origins of a job's backups in the repository it writes.
func NewOrigins(list []Origin) *Origins {
	o := &Origins{byID: make(map[string][]Origin, len(list))}
	for _, x := range list {
		o.byID[x.ID] = append(o.byID[x.ID], x)
	}
	return o
}

// Copies is o for the repository that holds copies of those backups.
func (o *Origins) Copies() *Origins {
	if o == nil {
		return nil
	}
	return &Origins{byID: o.byID, copies: true}
}

// OriginClass is how far the console's records confirm a snapshot.
type OriginClass int

const (
	OriginUnknown OriginClass = iota // no run of the console made it
	OriginOddDate                    // its date does not fit the run that made it
	OriginRegular
	OriginLocal // started on the computer
)

// Class tells what the console knows about sn.
func (o *Origins) Class(sn *Snapshot) OriginClass {
	id := sn.ID.String()
	if o.copies {
		id = ""
		for _, t := range sn.Tags {
			if v, ok := strings.CutPrefix(t, CopyOfTag); ok {
				id = v
			}
		}
	}
	class := OriginUnknown
	for _, x := range o.byID[id] {
		switch {
		case x.Recovered && sn.Recovered():
			return OriginRegular
		case x.Recovered || sn.Recovered(),
			sn.Time.Before(time.Unix(x.From, 0).Add(-originMargin)),
			sn.Time.After(time.Unix(x.To, 0).Add(originMargin)):
			class = OriginOddDate
		case x.Local:
			return OriginLocal
		default:
			return OriginRegular
		}
	}
	return class
}

func (o *Origins) confirmed(sn *Snapshot) bool { return o.Class(sn) >= OriginRegular }

// JobRetentionRemoveBy is JobRetentionRemove with what the console knows:
//
//   - A regular backup is removed only when the policy removes it among the
//     regular ones alone: no backup with a false date, none the console does
//     not know and none started on the computer takes its place.
//   - Backups started on the computer follow localRemove.
//   - The others are removed as before (among all).
//
// Except for the backups started on the computer, nothing is removed that the
// rules without origins would keep.
func JobRetentionRemoveBy(sns []*Snapshot, p RetentionPolicy, o *Origins) []*Snapshot {
	all := JobRetentionRemove(sns, p)
	if o == nil || p.Empty() {
		return all
	}
	before := map[*Snapshot]bool{}
	for _, sn := range all {
		before[sn] = true
	}
	isLog := func(sn *Snapshot) bool { return sn.SQL != nil && sn.SQL.Kind == "log" }
	remove := map[*Snapshot]bool{}
	var regular, local, logs []*Snapshot
	for _, sn := range sns {
		switch c := o.Class(sn); {
		case c < OriginRegular:
			remove[sn] = before[sn]
		case isLog(sn): // follow the full backups, below
			logs = append(logs, sn)
		case c == OriginLocal:
			local = append(local, sn)
		default:
			regular = append(regular, sn)
		}
	}
	for _, sn := range JobRetentionRemove(regular, p) {
		remove[sn] = before[sn]
	}
	for _, sn := range localRemove(local, regular, before, p) {
		remove[sn] = true
	}
	if len(logs) > 0 {
		var oldest time.Time
		for _, sn := range slices.Concat(regular, local) {
			if !remove[sn] && (oldest.IsZero() || sn.Time.Before(oldest)) {
				oldest = sn.Time
			}
		}
		for _, sn := range logs {
			remove[sn] = before[sn] && (oldest.IsZero() || sn.Time.Before(oldest))
		}
	}
	var out []*Snapshot
	for _, sn := range sns {
		if remove[sn] {
			out = append(out, sn)
		}
	}
	return out
}

// localRemove selects the backups started on the computer that go. Of those
// older than the newest regular backup the LocalKept newest stay, unless the
// policy (before: what it removes among all backups) does not want them and they
// are older than what its shortest rule keeps. More than LocalKept stay only
// while the regular backups do not fill the policy yet and it wants them: a job
// that was mostly started on the computer must not lose its history with the
// first regular backup. Without a regular backup after them they are what
// protects the computer: then the policy counts them on their own. Each part of
// a split VMware backup is on its own.
func localRemove(local, regular []*Snapshot, before map[*Snapshot]bool, p RetentionPolicy) []*Snapshot {
	if len(local) == 0 {
		return nil
	}
	byPolicy, gone := map[*Snapshot]bool{}, map[*Snapshot]bool{}
	for _, sn := range JobRetentionRemove(local, p) {
		byPolicy[sn] = true
	}
	parts := map[string][]*Snapshot{}
	for _, sn := range regular {
		if !sn.Recovered() {
			parts[partTag(sn)] = append(parts[partTag(sn)], sn)
		}
	}
	sorted := slices.Clone(local)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Time.After(sorted[j].Time) })
	rank := map[string]int{}
	for _, sn := range sorted {
		k := partTag(sn)
		reg := parts[k]
		if !slices.ContainsFunc(reg, func(r *Snapshot) bool { return r.Time.After(sn.Time) }) {
			gone[sn] = byPolicy[sn]
			continue
		}
		rank[k]++
		if rank[k] > LocalKept {
			gone[sn] = before[sn] || policyFull(reg, p)
		} else {
			gone[sn] = before[sn] && sn.Time.Before(shortestReach(reg, p))
		}
	}
	var out []*Snapshot
	for _, sn := range sorted {
		if gone[sn] {
			out = append(out, sn)
		}
	}
	return out
}

// policyFull tells whether sns take every place that every rule of p has.
func policyFull(sns []*Snapshot, p RetentionPolicy) bool {
	for _, r := range []struct {
		n   int
		one RetentionPolicy
	}{
		{p.KeepLast, RetentionPolicy{KeepLast: p.KeepLast}},
		{p.KeepDaily, RetentionPolicy{KeepDaily: p.KeepDaily}},
		{p.KeepWeekly, RetentionPolicy{KeepWeekly: p.KeepWeekly}},
		{p.KeepMonthly, RetentionPolicy{KeepMonthly: p.KeepMonthly}},
		{p.KeepYearly, RetentionPolicy{KeepYearly: p.KeepYearly}},
	} {
		if r.n <= 0 {
			continue
		}
		if keep, _ := applyPolicy(sns, r.one, time.Local); len(keep) < r.n {
			return false
		}
	}
	return true
}

// shortestReach is the time of the oldest backup the policy's shortest rule
// keeps; zero while that rule still has free places.
func shortestReach(sns []*Snapshot, p RetentionPolicy) time.Time {
	var one RetentionPolicy
	n := 0
	switch {
	case p.KeepLast > 0:
		n, one.KeepLast = p.KeepLast, p.KeepLast
	case p.KeepDaily > 0:
		n, one.KeepDaily = p.KeepDaily, p.KeepDaily
	case p.KeepWeekly > 0:
		n, one.KeepWeekly = p.KeepWeekly, p.KeepWeekly
	case p.KeepMonthly > 0:
		n, one.KeepMonthly = p.KeepMonthly, p.KeepMonthly
	default:
		n, one.KeepYearly = p.KeepYearly, p.KeepYearly
	}
	keep, _ := applyPolicy(sns, one, time.Local)
	if n == 0 || len(keep) < n {
		return time.Time{}
	}
	return keep[len(keep)-1].Time // newest first
}
