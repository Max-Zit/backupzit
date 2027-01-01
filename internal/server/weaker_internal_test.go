package server

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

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

// The RPO switched off and the command before the backup removed wait for the
// second person, who is told; the request holds no text of the command.
func TestHoldRPOAndPreCommand(t *testing.T) {
	old := Job{Kind: JobFiles, Name: "db", Paths: []string{"/dump"}, Options: JobOptions{RPOHours: 26, PreCommand: "dump --password=s3cret", CommandMinutes: 90}}
	cur := old
	cur.Options.RPOHours, cur.Options.PreCommand, cur.Options.CommandMinutes = 0, "", 0
	wanted := cur
	c, ok := holdWeakened(old, &cur)
	if !ok || strings.Join(c.Held, ",") != "rpo,pre_command" || len(c.Reasons) != 2 {
		t.Fatalf("held %v %+v", c.Held, c.Reasons)
	}
	if !sameJSON(cur.Options, old.Options) {
		t.Errorf("saved before the approval: %+v", cur.Options)
	}
	b, err := json.Marshal(c)
	if err != nil || strings.Contains(string(b), "s3cret") {
		t.Fatalf("payload %s %v", b, err)
	}
	var got jobChange
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	j := cur
	if err := applyHeld(&j, got); err != nil || !sameJSON(j.Options, wanted.Options) {
		t.Errorf("carried out: %v %+v", err, j.Options)
	}
	for name, change := range map[string]func(*JobOptions){
		"another command": func(o *JobOptions) { o.PreCommand = "dump --all" },
		"another RPO":     func(o *JobOptions) { o.RPOHours = 48 },
	} {
		j := old
		change(&j.Options)
		if err := applyHeld(&j, got); err != errJobChangedMeanwhile {
			t.Errorf("%s since the request: %v", name, err)
		}
	}
	// Another command is in the request only sealed, and carried out.
	box, err := newSecretBox(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	st := &Store{box: box}
	cur = old
	cur.Options.PreCommand = "dump --all --password=n3w"
	if c, ok = holdWeakened(old, &cur); !ok || strings.Join(c.Held, ",") != "pre_command" || c.Reasons[0].Format != "The command before the backup is changed" || cur.Options.PreCommand != old.Options.PreCommand {
		t.Fatalf("another command: %+v, saved %q", c, cur.Options.PreCommand)
	}
	st.sealPreCommand(&c, "dump --all --password=n3w")
	if b, _ = json.Marshal(c); strings.Contains(string(b), "n3w") || strings.Contains(string(b), "s3cret") {
		t.Errorf("payload %s", b)
	}
	j = cur
	if err := applyHeld(&j, c); err == nil {
		t.Error("carried out with a command that was not opened")
	}
	j = cur
	if err := st.openPreCommand(&c); err != nil {
		t.Fatal(err)
	}
	if err := applyHeld(&j, c); err != nil || j.Options.PreCommand != "dump --all --password=n3w" || j.Options.CommandMinutes != 90 {
		t.Errorf("another command carried out: %v %+v", err, j.Options)
	}
	for _, r := range []struct {
		old, cur int
		want     bool
	}{{26, 0, true}, {0, 0, false}, {26, 168, false}, {26, 169, true}, {100, 200, false}, {100, 201, true}, {26, 52, false}, {0, 8760, false}, {200, 26, false}} {
		if rpoWeaker(r.old, r.cur) != r.want {
			t.Errorf("RPO %d to %d", r.old, r.cur)
		}
	}
	// Only the command before the backup goes: the time limit of the other stays.
	old.Options.PostCommand = "sync"
	cur = old
	cur.Options.PreCommand = ""
	if c, _ = holdWeakened(old, &cur); applyHeld(&cur, c) != nil || cur.Options.PreCommand != "" || cur.Options.CommandMinutes != 90 {
		t.Errorf("one of two commands: %+v", cur.Options)
	}
}
