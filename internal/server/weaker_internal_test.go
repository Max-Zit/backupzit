package server

import "testing"

func TestRestoreTestsWeaker(t *testing.T) {
	base := RestoreTestSettings{Enabled: true, Every: "weekly", Files: 10, MaxMB: 100, Blocks: 100, BootVMs: true, BootMinutes: 5,
		CheckEvery: "monthly", CheckCloud: true}
	window := func(from, to int, days ...int) func(*RestoreTestSettings) {
		return func(x *RestoreTestSettings) {
			x.CheckWindow, x.CheckFrom, x.CheckTo, x.CheckDays = true, from, to, days
		}
	}
	week := []int{0, 1, 2, 3, 4, 5, 6}
	with := func(x RestoreTestSettings, f func(*RestoreTestSettings)) RestoreTestSettings { f(&x); return x }
	night := with(base, window(22, 6, week...))
	checksOff := with(base, func(x *RestoreTestSettings) { x.CheckEvery = "off" })
	testsOff := with(base, func(x *RestoreTestSettings) { x.Enabled = false })
	for name, c := range map[string]struct {
		cur, x RestoreTestSettings
		want   bool
	}{
		"same":                  {base, base, false},
		"fewer files":           {base, with(base, func(x *RestoreTestSettings) { x.Files = 9 }), true},
		"less data":             {base, with(base, func(x *RestoreTestSettings) { x.MaxMB = 1 }), true},
		"fewer blocks":          {base, with(base, func(x *RestoreTestSettings) { x.Blocks = 1 }), true},
		"more of each":          {base, with(base, func(x *RestoreTestSettings) { x.Files, x.MaxMB, x.Blocks = 20, 200, 200 }), false},
		"no boot tests":         {base, with(base, func(x *RestoreTestSettings) { x.BootVMs = false }), true},
		"no cloud storage":      {base, with(base, func(x *RestoreTestSettings) { x.CheckCloud = false }), true},
		"a window":              {base, night, true},
		"a window of all hours": {base, with(base, window(0, 0, week...)), false},
		"window gone":           {night, base, false},
		"same window":           {night, night, false},
		"longer window":         {night, with(base, window(20, 7, week...)), false},
		"one hour lost":         {night, with(base, window(22, 5, week...)), true},
		"moved window":          {night, with(base, window(21, 5, week...)), true},
		"one day lost":          {night, with(base, window(22, 6, 0, 1, 2, 3, 4, 5)), true},
		"no checks anyway":      {checksOff, with(checksOff, func(x *RestoreTestSettings) { x.CheckCloud = false; window(1, 2, 1)(x) }), false},
		"no tests anyway":       {testsOff, with(testsOff, func(x *RestoreTestSettings) { x.Files, x.BootVMs = 1, false }), false},
	} {
		if got := c.x.weakerThan(c.cur); got != c.want {
			t.Errorf("%s: weaker %v", name, got)
		}
	}
}

func TestUpdateSettingsWeaker(t *testing.T) {
	n := func(v int) *int { return &v }
	base := UpdateSettings{Notify: true, AutoAgents: true, AutoInstall: true, AutoAfterDays: n(3), KeepPreUpgrade: n(3)}
	for name, c := range map[string]struct {
		change func(*UpdateSettings)
		want   bool
	}{
		"same":                  {func(*UpdateSettings) {}, false},
		"longer wait":           {func(u *UpdateSettings) { u.AutoAfterDays = n(4) }, true},
		"shorter wait":          {func(u *UpdateSettings) { u.AutoAfterDays = n(0) }, false},
		"agents by hand":        {func(u *UpdateSettings) { u.AutoAgents = false }, true},
		"fewer copies":          {func(u *UpdateSettings) { u.KeepPreUpgrade = n(1) }, true},
		"more copies":           {func(u *UpdateSettings) { u.KeepPreUpgrade = n(9) }, false},
		"defaults are the same": {func(u *UpdateSettings) { u.AutoAfterDays, u.KeepPreUpgrade = nil, nil }, false},
		"console by hand":       {func(u *UpdateSettings) { u.AutoInstall = false }, true},
	} {
		u := base
		c.change(&u)
		if got := u.weakerThan(base); got != c.want {
			t.Errorf("%s: weaker %v", name, got)
		}
	}
	if (UpdateSettings{AutoAfterDays: n(60)}).weakerThan(UpdateSettings{}) {
		t.Error("a longer wait without automatic installation counts as weaker")
	}
}
