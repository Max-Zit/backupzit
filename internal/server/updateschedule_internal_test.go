package server

import (
	"testing"
	"time"
)

// The next automatic release check is 6 hours after the last one, at once
// when that is past, and never more than 6 hours away (a last check in the
// future after the clock was set back).
func TestUpdateCheckWait(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	every := 6 * time.Hour
	for _, c := range []struct {
		name string
		last time.Time
		want time.Duration
	}{
		{"1 hour ago", now.Add(-time.Hour), 5 * time.Hour},
		{"just now (manual check)", now, every},
		{"exactly 6 hours ago", now.Add(-every), 0},
		{"7 hours ago", now.Add(-7 * time.Hour), -time.Hour},
		{"in the future", now.Add(48 * time.Hour), every},
	} {
		if got := updateCheckWait(c.last, now, every); got != c.want {
			t.Errorf("%s: wait %v, want %v", c.name, got, c.want)
		}
	}
	if got := updateCheckWait(time.Time{}, now, every); got > 0 {
		t.Errorf("never checked: wait %v, want due now", got)
	}
}
