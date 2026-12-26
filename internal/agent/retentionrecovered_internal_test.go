package agent

import (
	"slices"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/repo"
)

// A restore point recovered from an interrupted backup never takes a slot
// of the policy (0.73 review M2): with "keep last 3" and three complete
// backups, a run of failures with recoveries keeps all three complete ones
// and the recovered points; the next complete backup lets the recovered
// points go and the policy keeps the newest three complete ones.
func TestRetentionRecoveredPointsTakeNoSlot(t *testing.T) {
	day := func(d int) time.Time { return time.Date(2026, 12, d, 22, 0, 0, 0, time.UTC) }
	snap := func(d int, recovered bool) *repo.Snapshot {
		tags := []string{"job:1"}
		if recovered {
			tags = append(tags, repo.RecoveredTags...)
		}
		sn := &repo.Snapshot{Time: day(d), Tags: tags}
		sn.ID[0] = byte(d)
		return sn
	}
	names := func(sns []*repo.Snapshot) []int {
		var out []int
		for _, sn := range sns {
			out = append(out, int(sn.ID[0]))
		}
		slices.Sort(out)
		return out
	}
	policy := repo.RetentionPolicy{KeepLast: 3}
	mon, tue, wed := snap(1, false), snap(2, false), snap(3, false)
	thu, fri := snap(4, true), snap(5, true)

	mine := []*repo.Snapshot{mon, tue, wed, thu, fri}
	if got := names(retentionRemove(mine, policy)); len(got) != 0 {
		t.Fatalf("recovered points pushed complete backups out: removes days %v", got)
	}
	// A daily bucket either: Thursday and Friday have only recovered points.
	if got := names(retentionRemove(mine, repo.RetentionPolicy{KeepDaily: 3})); len(got) != 0 {
		t.Fatalf("recovered points took daily slots: removes days %v", got)
	}

	// Saturday is complete: the recovered points are older than it and go,
	// the policy keeps Tuesday, Wednesday and Saturday.
	sat := snap(6, false)
	mine = append(mine, sat)
	if got, want := names(retentionRemove(mine, policy)), []int{1, 4, 5}; !slices.Equal(got, want) {
		t.Fatalf("removes days %v, want %v", got, want)
	}

	// A recovered point newer than every complete backup stays.
	sun := snap(7, true)
	mine = append(mine, sun)
	if got := names(retentionRemove(mine, policy)); slices.Contains(got, 7) {
		t.Fatalf("the newest recovered point was removed: %v", got)
	}

	// The same through retentionPlan (job retention) and the copy job's
	// selection.
	run := api.Run{JobID: 1, Retention: &policy}
	remove, _, _ := retentionPlan(mine, run)
	if got, want := names(remove), []int{1, 4, 5}; !slices.Equal(got, want) {
		t.Fatalf("retentionPlan removes days %v, want %v", got, want)
	}
	if keep, _ := copySelection(mine, &policy, nil); !slices.Contains(keep, sun) || slices.Contains(keep, thu) {
		t.Fatalf("copy selection: %v", names(keep))
	}
}
