package repo_test

import (
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

// 0.75 review S1: RetentionPlan, shared by the agent and the console,
// never removes a pinned snapshot, and a recovered point does not take
// the slot of "keep last 1".
func TestRetentionPlanPinnedAndRecovered(t *testing.T) {
	snap := func(n int, tags ...string) *repo.Snapshot {
		sn := &repo.Snapshot{Time: time.Date(2026, 12, n, 22, 0, 0, 0, time.UTC), Tags: append([]string{"job:1"}, tags...)}
		sn.ID[0] = byte(n)
		return sn
	}
	a, b, c := snap(1), snap(2), snap(3, repo.RecoveredTags...)
	mine := []*repo.Snapshot{a, b, c}
	remove, _, _ := repo.RetentionPlan(mine, repo.RetentionPolicy{KeepLast: 1}, nil)
	if len(remove) != 1 || remove[0] != a {
		t.Fatalf("removes %d snapshots, want only the oldest complete one", len(remove))
	}
	remove, _, _ = repo.RetentionPlan(mine, repo.RetentionPolicy{KeepLast: 1}, func(sn *repo.Snapshot) bool { return sn == a })
	if len(remove) != 0 {
		t.Fatalf("a pinned snapshot is removed")
	}
}
