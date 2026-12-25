package repo

import (
	"fmt"
	"math/rand/v2"
	"testing"
	"time"
)

// Retention runs after every backup, so it sees only what the runs before it
// left. Over years of random backups, zones and policies the result must be
// the one the policy gives on the whole history: no weekly, monthly or
// yearly backup may be lost on the way.
func TestRetentionStepByStepLosesNothing(t *testing.T) {
	r := rand.New(rand.NewPCG(5, 6))
	for round := range 60 {
		loc, err := time.LoadLocation([]string{"Europe/Belgrade", "America/St_Johns", "Pacific/Apia", "Asia/Kathmandu", "UTC"}[round%5])
		if err != nil {
			t.Skip(err)
		}
		p := RetentionPolicy{KeepLast: r.IntN(5), KeepDaily: r.IntN(9), KeepWeekly: r.IntN(6), KeepMonthly: r.IntN(14), KeepYearly: r.IntN(3)}
		if p.Empty() {
			p.KeepLast = 1
		}
		at := time.Date(2020, 1, 1, 0, 0, 0, 0, loc)
		var all, left []*Snapshot
		for i := 0; at.Year() < 2024; i++ {
			at = at.Add(time.Duration(1+r.IntN(60)) * time.Hour)
			if r.IntN(40) == 0 {
				at = at.AddDate(0, 0, r.IntN(70)) // switched off for a while
			}
			sn := &Snapshot{ID: Hash([]byte(fmt.Sprint(round, i))), Time: at.UTC()}
			all, left = append(all, sn), append(left, sn)
			left, _ = ApplyPolicy(left, p, loc)
		}
		want, _ := ApplyPolicy(all, p, loc)
		have := map[ID]bool{}
		for _, sn := range left {
			have[sn.ID] = true
		}
		for _, sn := range want {
			if !have[sn.ID] {
				t.Errorf("%v in %s: the backup of %s is gone", p, loc, sn.Time.In(loc))
			}
		}
		if len(left) != len(want) {
			t.Errorf("%v in %s: %d kept step by step, %d at once", p, loc, len(left), len(want))
		}
	}
}
