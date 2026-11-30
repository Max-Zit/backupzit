package server

import (
	"testing"
	"time"
)

// When an agent counts as missing (#84): 15 minutes by default, its own
// hours or days, or never; recovery agents never.
func TestAgentMissing(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) *time.Time { t := now.Add(-d); return &t }
	for _, c := range []struct {
		name     string
		a        Agent
		missing  bool
		alwaysOn bool
		minutes  int
	}{
		{"default, 10 min", Agent{LastSeen: ago(10 * time.Minute)}, false, true, 15},
		{"default, 16 min", Agent{LastSeen: ago(16 * time.Minute)}, true, true, 15},
		{"default, never connected", Agent{}, true, true, 15},
		{"8 hours, 7 h", Agent{MissingAfter: 8 * 60, LastSeen: ago(7 * time.Hour)}, false, false, 480},
		{"8 hours, 9 h", Agent{MissingAfter: 8 * 60, LastSeen: ago(9 * time.Hour)}, true, false, 480},
		{"3 days, 2 days", Agent{MissingAfter: 3 * 1440, LastSeen: ago(48 * time.Hour)}, false, false, 4320},
		{"never, 4 weeks", Agent{MissingAfter: missingNever, LastSeen: ago(28 * 24 * time.Hour)}, false, false, 0},
		{"recovery, 2 days", Agent{Recovery: true, LastSeen: ago(48 * time.Hour)}, false, false, 0},
	} {
		if got := c.a.Missing(now); got != c.missing {
			t.Errorf("%s: missing %v, want %v", c.name, got, c.missing)
		}
		if got := c.a.AlwaysOn(); got != c.alwaysOn {
			t.Errorf("%s: always on %v, want %v", c.name, got, c.alwaysOn)
		}
		if got := int(c.a.MissingThreshold() / time.Minute); got != c.minutes {
			t.Errorf("%s: threshold %d min, want %d", c.name, got, c.minutes)
		}
	}
}

// The form of the agent page: the choice and its number, with bounds.
func TestParseMissingAfter(t *testing.T) {
	for _, c := range []struct {
		unit, hours, days string
		want              int
		err               error
	}{
		{"default", "", "", 0, nil},
		{"never", "", "", missingNever, nil},
		{"hours", " 8 ", "x", 480, nil},
		{"hours", "720", "", 720 * 60, nil},
		{"hours", "721", "", 0, errMissingHours},
		{"hours", "0", "", 0, errMissingHours},
		{"hours", "", "", 0, errMissingHours},
		{"days", "", "365", 365 * 1440, nil},
		{"days", "", "366", 0, errMissingDays},
		{"days", "", "-1", 0, errMissingDays},
		{"", "", "", 0, errMissingUnit},
		{"weeks", "", "", 0, errMissingUnit},
	} {
		got, err := parseMissingAfter(c.unit, c.hours, c.days)
		if got != c.want || err != c.err {
			t.Errorf("%q %q %q: %d %v, want %d %v", c.unit, c.hours, c.days, got, err, c.want, c.err)
		}
	}
	// The form shows whole days as days, the rest as hours.
	for m, want := range map[int]string{0: "default", -1: "never", 480: "hours", 1440: "days", 36 * 60: "hours", 7 * 1440: "days"} {
		if got := (Agent{MissingAfter: m}).MissingUnit(); got != want {
			t.Errorf("%d min shown as %s, want %s", m, got, want)
		}
	}
	if a := (Agent{MissingAfter: 36 * 60}); a.MissingHours() != 36 || a.MissingDays() != 7 {
		t.Errorf("36 hours: form shows %d hours, %d days", a.MissingHours(), a.MissingDays())
	}
	if a := (Agent{MissingAfter: 3 * 1440}); a.MissingDays() != 3 || a.MissingHours() != 8 {
		t.Errorf("3 days: form shows %d days, %d hours", a.MissingDays(), a.MissingHours())
	}
}
