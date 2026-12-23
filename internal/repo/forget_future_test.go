package repo

import (
	"slices"
	"testing"
	"time"
)

// Backups dated in the future (a clock was wrong once) do not take the
// slots of the real ones (L7), and nothing is removed because of the rule
// that one list would have kept.
func TestPolicyFutureSnapshots(t *testing.T) {
	now := time.Now()
	snap := func(id byte, days int) *Snapshot {
		return &Snapshot{ID: ID{id}, Time: now.AddDate(0, 0, days)}
	}
	var sns []*Snapshot
	for i := range 6 { // six real ones, the newest today
		sns = append(sns, snap(byte(1+i), -i))
	}
	for i := range 4 { // four from the year after next
		sns = append(sns, snap(byte(101+i), 500+i))
	}
	for _, p := range []RetentionPolicy{{KeepLast: 3}, {KeepDaily: 3}, {KeepLast: 1, KeepWeekly: 2, KeepYearly: 1}} {
		_, before := applyPolicy(sns, p, time.UTC)
		keep, remove := ApplyPolicy(sns, p, time.UTC)
		if len(keep)+len(remove) != len(sns) {
			t.Fatalf("%v: %d kept and %d removed of %d", p, len(keep), len(remove), len(sns))
		}
		for _, sn := range remove {
			if !slices.Contains(before, sn) {
				t.Errorf("%v: %d is removed, one list kept it", p, sn.ID[0])
			}
		}
		if slices.Contains(remove, sns[0]) {
			t.Errorf("%v: today's backup is removed", p)
		}
	}
	if keep, _ := ApplyPolicy(sns, RetentionPolicy{KeepLast: 3}, time.UTC); len(keep) != 6 {
		t.Errorf("keep last 3 keeps %d, want 3 real ones and 3 from the future", len(keep))
	}

	// Log backups of a kept real full backup stay, and a recovered point is
	// not replaced by a backup from the future.
	full, log := snap(1, -2), snap(2, -1)
	full.SQL, log.SQL = &SQLBackup{Kind: "full"}, &SQLBackup{Kind: "log"}
	ahead := snap(3, 500)
	ahead.SQL = &SQLBackup{Kind: "full"}
	if rm := RetentionRemove([]*Snapshot{full, log, ahead}, RetentionPolicy{KeepLast: 1}); len(rm) != 0 {
		t.Errorf("%d of a full backup, its log and one from the future removed", len(rm))
	}
	rec := snap(4, 0)
	rec.Tags = RecoveredTags
	if rm := JobRetentionRemove([]*Snapshot{rec, snap(5, 500)}, RetentionPolicy{KeepLast: 1}); len(rm) != 0 {
		t.Error("the recovered point is removed")
	}
}
