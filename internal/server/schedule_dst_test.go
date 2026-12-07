package server

import (
	"testing"
	"time"
	_ "time/tzdata" // the zones below on machines without tz data
)

func mustZone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Skipf("time zone %s: %v", name, err)
	}
	return loc
}

// TestScheduleDST: a time the clock jumps over runs at the first valid
// minute after it, a time that comes twice runs once (0.71 X6); interval
// schedules keep their spacing through a repeated hour at least one interval
// long.
func TestScheduleDST(t *testing.T) {
	daily := func(times ...string) Schedule { return Schedule{Kind: SchedDaily, Times: times} }
	cases := []struct {
		name  string
		zone  string
		s     Schedule
		from  string // local wall clock "2006-01-02 15:04:05", or RFC 3339 with the offset
		wants []string
	}{
		// Europe/Belgrade 2026: 29 Mar 02:00 → 03:00, 25 Oct 03:00 → 02:00.
		{"belgrade daily in the gap", "Europe/Belgrade", daily("02:30"), "2026-03-28 12:00:00",
			[]string{"2026-03-29T03:00:00+02:00", "2026-03-30T02:30:00+02:00"}},
		{"belgrade daily at the gap start", "Europe/Belgrade", daily("02:00"), "2026-03-28 12:00:00",
			[]string{"2026-03-29T03:00:00+02:00", "2026-03-30T02:00:00+02:00"}},
		{"belgrade gap time and the next valid time run once", "Europe/Belgrade", daily("02:00", "03:00"), "2026-03-28 12:00:00",
			[]string{"2026-03-29T03:00:00+02:00", "2026-03-30T02:00:00+02:00", "2026-03-30T03:00:00+02:00"}},
		{"belgrade daily in the repeated hour runs once", "Europe/Belgrade", daily("02:30"), "2026-10-24 12:00:00",
			[]string{"2026-10-25T02:30:00+02:00", "2026-10-26T02:30:00+01:00"}},
		{"belgrade daily before and after the switch", "Europe/Belgrade", daily("01:00", "04:00"), "2026-10-24 12:00:00",
			[]string{"2026-10-25T01:00:00+02:00", "2026-10-25T04:00:00+01:00", "2026-10-26T01:00:00+01:00"}},
		{"belgrade weekly on Sunday in the gap", "Europe/Belgrade", Schedule{Kind: SchedDaily, Times: []string{"02:30"}, Days: []int{0}}, "2026-03-27 12:00:00",
			[]string{"2026-03-29T03:00:00+02:00", "2026-04-05T02:30:00+02:00"}},
		{"belgrade weekly on Sunday repeated", "Europe/Belgrade", Schedule{Kind: SchedDaily, Times: []string{"02:30"}, Days: []int{0}}, "2026-10-23 12:00:00",
			[]string{"2026-10-25T02:30:00+02:00", "2026-11-01T02:30:00+01:00"}},
		{"belgrade monthly on the switch day", "Europe/Belgrade", Schedule{Kind: SchedMonthly, DayOfMonth: 28, Times: []string{"02:30"}}, "2027-02-28 12:00:00",
			[]string{"2027-03-28T03:00:00+02:00", "2027-04-28T02:30:00+02:00"}},
		{"belgrade every 2 hours spring", "Europe/Belgrade", Schedule{Kind: SchedInterval, EveryMinutes: 120}, "2026-03-29 00:00:20",
			[]string{"2026-03-29T03:00:00+02:00", "2026-03-29T04:00:00+02:00", "2026-03-29T06:00:00+02:00"}},
		{"belgrade every 2 hours autumn: 02:00 once", "Europe/Belgrade", Schedule{Kind: SchedInterval, EveryMinutes: 120}, "2026-10-25 00:00:20",
			[]string{"2026-10-25T02:00:00+02:00", "2026-10-25T04:00:00+01:00", "2026-10-25T06:00:00+01:00"}},
		{"belgrade hourly spring", "Europe/Belgrade", Schedule{Kind: SchedInterval, EveryMinutes: 60}, "2026-03-29 00:30:00",
			[]string{"2026-03-29T01:00:00+01:00", "2026-03-29T03:00:00+02:00", "2026-03-29T04:00:00+02:00"}},
		{"belgrade hourly autumn keeps every hour", "Europe/Belgrade", Schedule{Kind: SchedInterval, EveryMinutes: 60}, "2026-10-25 01:30:00",
			[]string{"2026-10-25T02:00:00+02:00", "2026-10-25T02:00:00+01:00", "2026-10-25T03:00:00+01:00"}},
		{"belgrade every 15 minutes spring", "Europe/Belgrade", Schedule{Kind: SchedInterval, EveryMinutes: 15}, "2026-03-29 01:40:00",
			[]string{"2026-03-29T01:45:00+01:00", "2026-03-29T03:00:00+02:00", "2026-03-29T03:15:00+02:00"}},
		{"belgrade every 15 minutes autumn keeps every 15 minutes", "Europe/Belgrade", Schedule{Kind: SchedInterval, EveryMinutes: 15}, "2026-10-25T02:40:00+02:00",
			[]string{"2026-10-25T02:45:00+02:00", "2026-10-25T02:00:00+01:00", "2026-10-25T02:15:00+01:00",
				"2026-10-25T02:30:00+01:00", "2026-10-25T02:45:00+01:00", "2026-10-25T03:00:00+01:00"}},
		{"belgrade window inside the gap still runs", "Europe/Belgrade", Schedule{Kind: SchedInterval, EveryMinutes: 15, FromHour: 2, ToHour: 3}, "2026-03-28 12:00:00",
			[]string{"2026-03-29T03:00:00+02:00", "2026-03-30T02:00:00+02:00"}},
		{"belgrade legacy cron in the gap", "Europe/Belgrade", Schedule{Kind: "cron", cron: "30 2 1-31 * *"}, "2026-03-28 12:00:00",
			[]string{"2026-03-29T03:00:00+02:00", "2026-03-30T02:30:00+02:00"}},

		// America/New_York 2026: 8 Mar 02:00 → 03:00, 1 Nov 02:00 → 01:00.
		{"new york daily in the gap", "America/New_York", daily("02:30"), "2026-03-07 12:00:00",
			[]string{"2026-03-08T03:00:00-04:00", "2026-03-09T02:30:00-04:00"}},
		{"new york daily repeated", "America/New_York", daily("01:30"), "2026-10-31 12:00:00",
			[]string{"2026-11-01T01:30:00-04:00", "2026-11-02T01:30:00-05:00"}},
		{"new york monthly in the gap", "America/New_York", Schedule{Kind: SchedMonthly, DayOfMonth: 8, Times: []string{"02:30"}}, "2026-02-08 12:00:00",
			[]string{"2026-03-08T03:00:00-04:00", "2026-04-08T02:30:00-04:00"}},
		{"new york monthly repeated", "America/New_York", Schedule{Kind: SchedMonthly, DayOfMonth: 1, Times: []string{"01:30"}}, "2026-10-01 12:00:00",
			[]string{"2026-11-01T01:30:00-04:00", "2026-12-01T01:30:00-05:00"}},
		{"new york every 4 hours autumn", "America/New_York", Schedule{Kind: SchedInterval, EveryMinutes: 240, FromHour: 1, ToHour: 24}, "2026-10-31 22:00:00",
			[]string{"2026-11-01T01:00:00-04:00", "2026-11-01T05:00:00-05:00"}},

		// Australia/Sydney 2026 (southern hemisphere): 5 Apr 03:00 → 02:00, 4 Oct 02:00 → 03:00.
		{"sydney daily repeated in April", "Australia/Sydney", daily("02:30"), "2026-04-04 12:00:00",
			[]string{"2026-04-05T02:30:00+11:00", "2026-04-06T02:30:00+10:00"}},
		{"sydney daily in the October gap", "Australia/Sydney", daily("02:30"), "2026-10-03 12:00:00",
			[]string{"2026-10-04T03:00:00+11:00", "2026-10-05T02:30:00+11:00"}},
		{"sydney monthly in the October gap", "Australia/Sydney", Schedule{Kind: SchedMonthly, DayOfMonth: 4, Times: []string{"02:15"}}, "2026-09-04 12:00:00",
			[]string{"2026-10-04T03:00:00+11:00", "2026-11-04T02:15:00+11:00"}},
		{"sydney every 2 hours April", "Australia/Sydney", Schedule{Kind: SchedInterval, EveryMinutes: 120}, "2026-04-05 01:00:00",
			[]string{"2026-04-05T02:00:00+11:00", "2026-04-05T04:00:00+10:00"}},

		// Australia/Lord_Howe 2026 (30-minute switch): 5 Apr 02:00 → 01:30, 4 Oct 02:00 → 02:30.
		{"lord howe daily repeated", "Australia/Lord_Howe", daily("01:45"), "2026-04-04 12:00:00",
			[]string{"2026-04-05T01:45:00+11:00", "2026-04-06T01:45:00+10:30"}},
		{"lord howe daily in the gap", "Australia/Lord_Howe", daily("02:15"), "2026-10-03 12:00:00",
			[]string{"2026-10-04T02:30:00+11:00", "2026-10-05T02:15:00+11:00"}},
		{"lord howe every 15 minutes through the repeat", "Australia/Lord_Howe", Schedule{Kind: SchedInterval, EveryMinutes: 15}, "2026-04-05T01:40:00+11:00",
			[]string{"2026-04-05T01:45:00+11:00", "2026-04-05T01:30:00+10:30", "2026-04-05T01:45:00+10:30", "2026-04-05T02:00:00+10:30"}},
		{"lord howe every 30 minutes through the repeat", "Australia/Lord_Howe", Schedule{Kind: SchedInterval, EveryMinutes: 30}, "2026-04-05T01:20:00+11:00",
			[]string{"2026-04-05T01:30:00+11:00", "2026-04-05T01:30:00+10:30", "2026-04-05T02:00:00+10:30"}},

		{"utc has no switches", "UTC", daily("02:30"), "2026-03-29 00:00:00",
			[]string{"2026-03-29T02:30:00Z", "2026-03-30T02:30:00Z"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			loc := mustZone(t, c.zone)
			s := c.s
			if s.cron == "" {
				if err := s.Validate(); err != nil {
					t.Fatal(err)
				}
			}
			from, err := time.ParseInLocation("2006-01-02 15:04:05", c.from, loc)
			if err != nil {
				if from, err = time.Parse(time.RFC3339, c.from); err != nil {
					t.Fatal(err)
				}
				from = from.In(loc)
			}
			at := from
			for i, w := range c.wants {
				want, err := time.Parse(time.RFC3339, w)
				if err != nil {
					t.Fatal(err)
				}
				at = s.Next(at)
				if !at.Equal(want) {
					t.Fatalf("run %d: got %s want %s", i+1, at.Format(time.RFC3339), w)
				}
				if at.Location() != loc {
					t.Fatalf("run %d: location %v, want %v", i+1, at.Location(), loc)
				}
			}
		})
	}
}

// TestScheduleDSTYear plays a year of scheduler ticks (the marker is the
// queue time, a little after the run time) in several zones: no wall-clock
// time runs twice on a day, every daily time runs every day, and outside
// the switch days the times are exactly what cron gave before.
func TestScheduleDSTYear(t *testing.T) {
	schedules := []Schedule{
		{Kind: SchedDaily, Times: []string{"02:30"}},
		{Kind: SchedDaily, Times: []string{"01:15", "02:00", "03:00", "22:00"}, Days: []int{0, 3, 6}},
		{Kind: SchedMonthly, DayOfMonth: 5, Times: []string{"02:30"}},
		{Kind: SchedInterval, EveryMinutes: 120},
		{Kind: SchedInterval, EveryMinutes: 360, FromHour: 1, ToHour: 23},
		{Kind: SchedInterval, EveryMinutes: 30},
	}
	for _, zone := range []string{"Europe/Belgrade", "America/New_York", "Australia/Sydney", "Australia/Lord_Howe", "UTC"} {
		loc := mustZone(t, zone)
		// switchDay reports whether the offset changes within a day of t.
		switchDay := func(tm time.Time) bool {
			d := time.Date(tm.In(loc).Year(), tm.In(loc).Month(), tm.In(loc).Day(), 0, 0, 0, 0, loc)
			_, o1 := d.Add(-24 * time.Hour).Zone()
			_, o2 := d.Add(48 * time.Hour).Zone()
			return o1 != o2
		}
		for _, s := range schedules {
			if err := s.Validate(); err != nil {
				t.Fatal(err)
			}
			from := time.Date(2026, 1, 1, 0, 0, 0, 0, loc)
			end := from.AddDate(1, 0, 0)
			seen := map[string]bool{}
			days := map[string]int{}
			prev := from
			for at := s.Next(from); at.Before(end); at = s.Next(at.Add(20 * time.Second)) {
				if !at.After(prev) {
					t.Fatalf("%s %s: %s not after %s", zone, s.Describe(), at, prev)
				}
				l := at.In(loc)
				days[l.Format("2006-01-02")]++
				if s.Kind != SchedInterval || s.EveryMinutes > 60 {
					key := l.Format("2006-01-02 15:04")
					if seen[key] {
						t.Errorf("%s %s: %s ran twice", zone, s.Describe(), key)
					}
					seen[key] = true
				}
				if !switchDay(prev) && !switchDay(at) {
					var old time.Time
					for _, expr := range s.crons() {
						c, _ := cronParser.Parse(expr)
						if n := c.Next(prev.Add(20 * time.Second)); old.IsZero() || n.Before(old) {
							old = n
						}
					}
					if prev == from {
						old = s.Next(from) // the first run has no marker yet
					}
					if !old.Equal(at) {
						t.Errorf("%s %s: after %s got %s, cron gave %s", zone, s.Describe(), prev, at, old)
					}
				}
				prev = at
			}
			if s.Kind == SchedDaily && len(s.Days) == 0 {
				for d := from; d.Before(end); d = d.AddDate(0, 0, 1) {
					if n := days[d.Format("2006-01-02")]; n != len(s.Times) {
						t.Errorf("%s %s: %d runs on %s", zone, s.Describe(), n, d.Format("2006-01-02"))
					}
				}
			}
			if s.Kind == SchedMonthly && len(days) != 12 {
				t.Errorf("%s %s: ran on %d days in a year, want 12", zone, s.Describe(), len(days))
			}
		}
	}
}
