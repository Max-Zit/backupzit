package repo

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"
)

// originSet builds a job's snapshots together with the console's records.
type originSet struct {
	n    int
	sns  []*Snapshot
	list []Origin
}

func (s *originSet) add(at time.Time) *Snapshot {
	s.n++
	sn := &Snapshot{ID: ID{byte(s.n), byte(s.n >> 8), 1}, Time: at}
	s.sns = append(s.sns, sn)
	return sn
}

// run is a backup the console started (or the computer, with local).
func (s *originSet) run(at time.Time, local bool) *Snapshot {
	sn := s.add(at)
	s.list = append(s.list, Origin{ID: sn.ID.String(), From: at.Unix(), To: at.Add(time.Minute).Unix(), Local: local})
	return sn
}

// Snapshots with a false date and snapshots no run made push no real backup
// out, neither in the job's repository nor in its off-site copy (audit H3).
func TestForgedDatesRemoveNothing(t *testing.T) {
	now := time.Now()
	for _, p := range []RetentionPolicy{{KeepLast: 5}, {KeepDaily: 5}, {KeepLast: 2, KeepDaily: 5, KeepWeekly: 3, KeepMonthly: 2, KeepYearly: 1}} {
		var s originSet
		var real []*Snapshot
		for i := range 5 {
			real = append(real, s.run(now.Add(-time.Duration(i)*24*time.Hour-2*time.Hour), false))
		}
		for i := range 40 { // unknown: around, before and after the real ones
			s.add(now.Add(-time.Duration(i) * 4 * time.Hour))
			s.add(now.Add(time.Duration(i) * 24 * time.Hour))
		}
		for i := range 10 { // a run made it, but its date is another one
			sn := s.run(now.Add(-time.Duration(i)*12*time.Hour), false)
			s.list[len(s.list)-1].From -= 40 * 86400
			s.list[len(s.list)-1].To -= 40 * 86400
			if c := NewOrigins(s.list).Class(sn); c != OriginOddDate {
				t.Fatalf("class %d of a date that does not fit", c)
			}
		}
		if rm := JobRetentionRemove(s.sns, p); !slices.ContainsFunc(real, func(sn *Snapshot) bool { return slices.Contains(rm, sn) }) {
			t.Fatalf("%v: the attack does not work without origins; the test proves nothing", p)
		}
		check := func(what string, sns, real []*Snapshot, o *Origins) {
			t.Helper()
			rm, _, _ := RetentionPlanBy(sns, p, o, nil)
			for _, sn := range real {
				if slices.Contains(rm, sn) {
					t.Errorf("%v, %s: the real backup of %s is removed", p, what, sn.Time)
				}
			}
		}
		check("repository", s.sns, real, NewOrigins(s.list))
		var copies, realCopies []*Snapshot
		for i, sn := range s.sns {
			c := &Snapshot{ID: ID{byte(i), byte(i >> 8), 2}, Time: sn.Time, Tags: []string{CopyOfTag + sn.ID.String()}}
			copies = append(copies, c)
			if slices.Contains(real, sn) {
				realCopies = append(realCopies, c)
			}
		}
		check("copy", copies, realCopies, NewOrigins(s.list).Copies())
	}
}

// The tag of a copy counts only in a repository a copy job writes.
func TestCopyTagOnlyInCopies(t *testing.T) {
	var s originSet
	sn := s.run(time.Now(), false)
	fake := &Snapshot{ID: ID{9}, Time: sn.Time, Tags: []string{CopyOfTag + sn.ID.String()}}
	o := NewOrigins(s.list)
	if o.Class(fake) != OriginUnknown || o.Copies().Class(fake) != OriginRegular || o.Copies().Class(sn) != OriginUnknown {
		t.Error("a copy tag counts in the wrong repository")
	}
}

func TestLocalBackupsRetention(t *testing.T) {
	now := time.Now().Add(-time.Hour)
	day := 24 * time.Hour
	p := RetentionPolicy{KeepLast: 7}

	// A daily job with four clicks a day for three weeks.
	var s originSet
	var regular, local []*Snapshot
	for d := range 21 {
		regular = append(regular, s.run(now.Add(-time.Duration(d)*day), false))
		for c := range 4 {
			local = append(local, s.run(now.Add(-time.Duration(d)*day-time.Duration(c+1)*time.Hour), true))
		}
	}
	rm := JobRetentionRemoveBy(s.sns, p, NewOrigins(s.list))
	for i, sn := range regular {
		if got := slices.Contains(rm, sn); got != (i >= 7) {
			t.Errorf("regular backup %d days old: removed %v", i, got)
		}
	}
	for i, sn := range local {
		if got := slices.Contains(rm, sn); got != (i >= LocalKept) {
			t.Errorf("local backup %d: removed %v", i, got)
		}
	}

	// One click only: it goes with the regular backups of its time.
	for age, want := range map[int]bool{2: false, 6: false, 8: true} {
		s = originSet{}
		for d := range 7 {
			s.run(now.Add(-time.Duration(d)*day), false)
		}
		one := s.run(now.Add(-time.Duration(age)*day+time.Hour), true)
		if got := slices.Contains(JobRetentionRemoveBy(s.sns, p, NewOrigins(s.list)), one); got != want {
			t.Errorf("a local backup of %d days ago: removed %v", age, got)
		}
	}

	// Places left in the rule: nothing goes for its age.
	s = originSet{}
	s.run(now, false)
	s.run(now.Add(-30*day), true)
	if rm := JobRetentionRemoveBy(s.sns, p, NewOrigins(s.list)); len(rm) != 0 {
		t.Error("removed although the rule has free places")
	}

	// Only started on the computer, or no regular one since: the policy.
	s = originSet{}
	s.run(now.Add(-100*day), false)
	for d := range 9 {
		s.run(now.Add(-time.Duration(d)*day), true)
	}
	if rm := JobRetentionRemoveBy(s.sns, p, NewOrigins(s.list)); len(rm) != 2 {
		t.Errorf("%d removed of nine with keep last 7, want 2", len(rm))
	}
}

// SQL Server: log backups follow the full backups that stay, whoever
// started those.
func TestOriginsSQLLogs(t *testing.T) {
	now := time.Now().Add(-time.Hour)
	for _, local := range []bool{false, true} {
		var s originSet
		var logs []*Snapshot
		for d := range 6 {
			at := now.Add(-time.Duration(d) * 24 * time.Hour)
			s.run(at, local).SQL = &SQLBackup{Kind: "full"}
			l := s.run(at.Add(time.Hour), false)
			l.SQL = &SQLBackup{Kind: "log"}
			logs = append(logs, l)
		}
		rm := JobRetentionRemoveBy(s.sns, RetentionPolicy{KeepLast: 3}, NewOrigins(s.list))
		for i, l := range logs {
			if got := slices.Contains(rm, l); got != (i >= 3) {
				t.Errorf("local %v: log of day %d removed %v", local, i, got)
			}
		}
	}
}

// A forged backup that claims to hold the VM does not end the protection of
// the newest good restore point of a VM that keeps failing.
func TestForgedGuestKeepsProtection(t *testing.T) {
	now := time.Now().Add(-time.Hour)
	var s originSet
	good := s.run(now.Add(-9*24*time.Hour), false)
	good.Guests = []Guest{{Name: "web"}}
	for d := range 3 {
		s.run(now.Add(-time.Duration(d)*24*time.Hour), false).Stats.Failed = []string{"web"}
	}
	s.add(now.Add(time.Minute)).Guests = []Guest{{Name: "web"}}
	p := RetentionPolicy{KeepLast: 3}
	if rm, _, _ := RetentionPlanBy(s.sns, p, nil, nil); !slices.Contains(rm, good) {
		t.Fatal("the attack does not work without origins; the test proves nothing")
	}
	if rm, _, _ := RetentionPlanBy(s.sns, p, NewOrigins(s.list), nil); slices.Contains(rm, good) {
		t.Error("the newest good restore point of the failing VM is removed")
	}
}

// Random histories: except for backups started on the computer nothing is
// removed that the rules without origins keep, the regular backups the policy
// chooses among themselves always stay, and something always stays.
func TestOriginsModel(t *testing.T) {
	rnd := rand.New(rand.NewPCG(83, 1)) // #nosec G404 -- a test
	now := time.Now()
	for i := range 3000 {
		var s originSet
		for range 1 + rnd.IntN(40) {
			at := now.Add(-time.Duration(rnd.IntN(200*24)) * time.Hour)
			var sn *Snapshot
			switch rnd.IntN(5) {
			case 0:
				sn = s.add(at)
			case 1:
				sn = s.run(at, true)
			case 2:
				sn = s.run(at, false)
				s.list[len(s.list)-1].To -= 9 * 86400
				s.list[len(s.list)-1].From -= 9 * 86400
			default:
				sn = s.run(at, false)
			}
			if rnd.IntN(3) == 0 {
				sn.Tags = append(sn.Tags, fmt.Sprintf("proxy:%d", rnd.IntN(2)))
			}
		}
		p := RetentionPolicy{KeepLast: rnd.IntN(4), KeepDaily: rnd.IntN(4), KeepWeekly: rnd.IntN(3), KeepMonthly: rnd.IntN(3), KeepYearly: rnd.IntN(2)}
		if p.Empty() {
			p.KeepLast = 1
		}
		o := NewOrigins(s.list)
		before, after := JobRetentionRemove(s.sns, p), JobRetentionRemoveBy(s.sns, p, o)
		if len(after) >= len(s.sns) {
			t.Fatalf("%d: everything removed", i)
		}
		var regular []*Snapshot
		for _, sn := range s.sns {
			if o.Class(sn) == OriginRegular {
				regular = append(regular, sn)
			}
		}
		gone := JobRetentionRemove(regular, p)
		for _, sn := range after {
			if o.Class(sn) == OriginLocal {
				continue
			}
			if !slices.Contains(before, sn) {
				t.Fatalf("%d (%v): removed one that stayed before", i, p)
			}
			if o.Class(sn) == OriginRegular && !slices.Contains(gone, sn) {
				t.Fatalf("%d (%v): a regular backup made room for another kind", i, p)
			}
		}
		for _, sn := range gone { // and they do not pile up either
			if slices.Contains(before, sn) && !slices.Contains(after, sn) {
				t.Fatalf("%d (%v): a regular backup the policy drops stays", i, p)
			}
		}
	}
}

// Four of them stay whatever the policy says, also with a daily rule and
// several on one day; the regular ones are not counted with them.
func TestLocalBackupsKeepFour(t *testing.T) {
	now := time.Now().Add(-time.Hour)
	for _, p := range []RetentionPolicy{{KeepLast: 3}, {KeepLast: 1}, {KeepDaily: 7}, {KeepMonthly: 2}} {
		var s originSet
		for d := range 7 {
			s.run(now.Add(-time.Duration(d)*24*time.Hour), false)
		}
		var local []*Snapshot
		for i := range 6 {
			local = append(local, s.run(now.Add(-time.Duration(i+1)*time.Minute), true))
		}
		rm := JobRetentionRemoveBy(s.sns, p, NewOrigins(s.list))
		for i, sn := range local {
			// Keep last 1: the regular backup it keeps is newer than all of them.
			if got, want := slices.Contains(rm, sn), i >= LocalKept || p.KeepLast == 1; got != want {
				t.Errorf("%v: local backup %d removed %v, want %v", p, i, got, want)
			}
		}
	}
}

// A job mostly started on the computer keeps its history when a regular backup
// comes along: more than LocalKept go only once the regular ones fill the policy
// (review of 0.83).
func TestLocalHistoryStaysUntilRegularFill(t *testing.T) {
	now, day := time.Now().Add(-time.Hour), 24*time.Hour
	p := RetentionPolicy{KeepDaily: 30, KeepMonthly: 12}
	var s originSet
	for d := range 40 {
		s.run(now.Add(-time.Duration(d+1)*day), true)
	}
	s.run(now, false)
	o := NewOrigins(s.list)
	if got, old := len(JobRetentionRemoveBy(s.sns, p, o)), len(JobRetentionRemove(s.sns, p)); got > old {
		t.Errorf("%d backups removed, the rules without origins remove %d", got, old)
	}
	// The regular ones fill it: four stay.
	p = RetentionPolicy{KeepLast: 5}
	for d := range 5 {
		s.run(now.Add(time.Duration(d+1)*time.Minute), false)
	}
	rm := JobRetentionRemoveBy(s.sns, p, NewOrigins(s.list))
	local := 0
	for _, x := range s.list {
		if x.Local && !slices.ContainsFunc(rm, func(sn *Snapshot) bool { return sn.ID.String() == x.ID }) {
			local++
		}
	}
	if local > LocalKept {
		t.Errorf("%d backups started on the computer stay", local)
	}
}

// The only backup of a day stays for the daily rule, also when it was started
// on the computer and the rule for the last ones is full.
func TestLocalOnlyOneOfItsDay(t *testing.T) {
	day := 24 * time.Hour
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.Local)
	var s originSet
	for _, d := range []int{0, 1, 2, 3, 5, 6} {
		s.run(now.Add(-time.Duration(d)*day), false)
	}
	one := s.run(now.Add(-4*day), true)
	if slices.Contains(JobRetentionRemoveBy(s.sns, RetentionPolicy{KeepLast: 3, KeepDaily: 30}, NewOrigins(s.list)), one) {
		t.Error("removed although the daily rule keeps it")
	}
}

// Backups started on the computer after the newest regular one do not push out
// the four before it.
func TestNewLocalBackupsPushNoneOut(t *testing.T) {
	now, day := time.Now().Add(-time.Hour), 24*time.Hour
	var s originSet
	var old []*Snapshot
	for i := range 4 {
		old = append(old, s.run(now.Add(-time.Duration(i+1)*time.Hour), true))
	}
	for d := range 7 {
		s.run(now.Add(-time.Duration(d)*day), false)
	}
	for i := range 4 {
		s.run(now.Add(time.Duration(i+1)*time.Minute), true)
	}
	rm := JobRetentionRemoveBy(s.sns, RetentionPolicy{KeepLast: 7}, NewOrigins(s.list))
	for i, sn := range old {
		if slices.Contains(rm, sn) {
			t.Errorf("older local backup %d removed", i)
		}
	}
}
