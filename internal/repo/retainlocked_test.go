package repo

import (
	"testing"
	"time"
)

// Locked restore points stay and take no place of the policy (#212).
func TestRetentionPlanLocked(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var sns []*Snapshot
	for i := range 8 {
		sn := &Snapshot{Time: base.AddDate(0, 0, i)}
		sn.ID[0] = byte(i + 1)
		sns = append(sns, sn)
	}
	locked := func(sn *Snapshot) bool { return sn == sns[2] || sn == sns[7] }
	remove, _, _ := RetentionPlanLocked(sns, RetentionPolicy{KeepLast: 3}, nil, locked, locked)
	got := map[*Snapshot]bool{}
	for _, sn := range remove {
		got[sn] = true
	}
	for i, sn := range sns {
		if want := i == 0 || i == 1 || i == 3; got[sn] != want {
			t.Errorf("backup %d removed: %v", i, got[sn])
		}
	}
}
