package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
)

func TestEstimatePercent(t *testing.T) {
	for _, c := range []struct {
		files, prevFiles, scanned, prevBytes uint64
		want                                 int
		ok                                   bool
	}{
		{4, 10, 0, 0, 40, true},        // agent before 0.44: files only
		{4, 10, 800, 1000, 60, true},   // average of 40% and 80%
		{12, 10, 500, 1000, 75, true},  // more files than before: size still counts
		{12, 10, 1200, 1000, 0, false}, // both past the previous backup
		{0, 10, 0, 1000, 0, false},     // nothing yet
		{9, 10, 990, 1000, 94, true},   // average 94.5 → 94
		{10, 10, 999, 1000, 99, true},  // never 100 before the end
		{3, 0, 300, 0, 0, false},       // no previous backup
	} {
		got, ok := estimatePercent(c.files, c.prevFiles, c.scanned, c.prevBytes)
		if got != c.want || ok != c.ok {
			t.Errorf("%+v: got %d %v", c, got, ok)
		}
	}
}

// A data check or repair reports data packs, not bytes: the pages show them
// as packs, with the percentage of packs read (#64). Backups keep bytes.
func TestProgressDataCheckInPacks(t *testing.T) {
	s := &Server{}
	s.live.set(7, []api.RunProgress{{RunID: 1, Done: 5300, Total: 7300}, {RunID: 2, Done: 5300, Total: 7300}, {RunID: 3, Done: 5300, Total: 7300}}, time.Now())
	runs := s.withProgress(context.Background(), []Run{
		{ID: 1, AgentID: 7, Status: "running", Kind: api.KindRepoCheck},
		{ID: 2, AgentID: 7, Status: "running", Kind: api.KindRepoRepair},
		{ID: 3, AgentID: 7, Status: "running", Kind: api.KindRestore},
	})
	if err := s.loadTemplates(); err != nil {
		t.Fatal(err)
	}
	tpl, ok := s.page("en", "run")
	if !ok {
		t.Fatal("no run page")
	}
	for i, want := range []string{"Data packs checked: 5300 / 7300", "Data packs checked: 5300 / 7300", "5.2 KiB / 7.1 KiB"} {
		p := runs[i].Progress
		if p == nil || p.Percent != 72 {
			t.Fatalf("run %d: %+v", i+1, p)
		}
		var b strings.Builder
		if err := tpl.ExecuteTemplate(&b, "runprog", p); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(b.String(), want) || (i == 2) == strings.Contains(b.String(), "packs") {
			t.Errorf("run %d shows %q, want %q", i+1, b.String(), want)
		}
	}
}

// A copy shows its step, the backup, a first copy, the speed over the last
// minutes and the time left; when no data moves for copyStallAfter while
// the agent reports, a warning, and the run is handed once for its notice
// (#75).
func TestCopyProgressSpeedAndStall(t *testing.T) {
	t0 := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	now := t0
	s := &Server{clock: func() time.Time { return now }}
	if err := s.loadTemplates(); err != nil {
		t.Fatal(err)
	}
	tpl, _ := s.page("en", "run")
	backup := time.Date(2026, 11, 20, 3, 0, 0, 0, time.UTC)
	report := func(done uint64) {
		s.live.set(7, []api.RunProgress{{RunID: 1, Done: done, Total: 6000 << 20, Stage: "copy", StageDone: 1, StageTotal: 3, Backup: &backup, First: true}}, now)
	}
	show := func() string {
		t.Helper()
		runs := s.withProgress(context.Background(), []Run{{ID: 1, AgentID: 7, Status: "running", Kind: api.KindCopy}})
		var b strings.Builder
		if err := tpl.ExecuteTemplate(&b, "runprog", runs[0].Progress); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	report(0)
	if got := show(); strings.Contains(got, "B/s") || strings.Contains(got, " left") {
		t.Errorf("a speed from one report: %s", got)
	}
	now = now.Add(time.Minute)
	report(600 << 20)
	got := show()
	for _, want := range []string{"Copying backup 1 of 3 (" + backup.Local().Format("2006-01-02 15:04") + ")", "first copy to this storage", "MiB/s", "about 9 min left"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q not in %s", want, got)
		}
	}
	if strings.Contains(got, "no data moved") {
		t.Error("a moving copy is shown as stalled")
	}
	now = now.Add(31 * time.Minute)
	report(600 << 20) // the agent still reports, nothing moves
	if got := show(); !strings.Contains(got, "no data moved for 31 min") {
		t.Errorf("no stall warning: %s", got)
	}
	if st := s.live.stalledCopies(now); len(st) != 1 || !st[1].Equal(t0.Add(time.Minute)) {
		t.Errorf("stalled copies %v", st)
	}
	if st := s.live.stalledCopies(now); len(st) != 0 {
		t.Errorf("a stalled run handed twice: %v", st)
	}
	now = now.Add(time.Minute)
	report(700 << 20)
	if got := show(); strings.Contains(got, "no data moved") {
		t.Errorf("still stalled after data moved: %s", got)
	}
	// The speeds of a finished copy.
	c := &CopyRunStats{Packed: 100 << 20, ReadSeconds: 10, BytesStored: 50 << 20, WriteSeconds: 0.5}
	if r, w := c.ReadSpeed(), c.WriteSpeed(); !strings.Contains(r, "10") || !strings.HasSuffix(r, "/s") || w != "" {
		t.Errorf("speeds %q %q", r, w)
	}
}

// A file backup does not know its size: the run page shows the bytes read,
// the files done and the speed over the last minutes, also while the first
// (large) file is still being read (#88). Data checks and runs in a later
// step show no speed.
func TestFileBackupProgressShowsTheSpeed(t *testing.T) {
	t0 := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	s := &Server{}
	if err := s.loadTemplates(); err != nil {
		t.Fatal(err)
	}
	tpl, _ := s.page("en", "run")
	show := func(kind string) string {
		t.Helper()
		runs := s.withProgress(context.Background(), []Run{{ID: 1, AgentID: 7, Status: "running", Kind: kind}})
		if runs[0].Progress == nil {
			return ""
		}
		var b strings.Builder
		if err := tpl.ExecuteTemplate(&b, "runprog", runs[0].Progress); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	// The first file, 50 GB, is still being read: no file is done yet.
	s.live.set(7, []api.RunProgress{{RunID: 1, Done: 1 << 30, Scanned: 1 << 30}}, t0)
	if got := show(api.KindBackup); !strings.Contains(got, "1.0 GiB") || strings.Contains(got, "B/s") {
		t.Errorf("one report: %s", got)
	}
	s.live.set(7, []api.RunProgress{{RunID: 1, Done: 7 << 30, Scanned: 7 << 30}}, t0.Add(time.Minute))
	if got := show(api.KindBackup); !strings.Contains(got, "7.0 GiB") || !strings.Contains(got, "102.4 MiB/s") || strings.Contains(got, " left") {
		t.Errorf("a minute later: %s", got)
	}
	if got := show(api.KindRepoCheck); strings.Contains(got, "B/s") {
		t.Errorf("a data check with a speed: %s", got)
	}
	s.live.set(7, []api.RunProgress{{RunID: 1, Done: 7 << 30, Files: 3, Scanned: 50 << 30, Stage: "locks", StageDone: 1, StageTotal: 9}}, t0.Add(2*time.Minute))
	if got := show(api.KindBackup); strings.Contains(got, "B/s") {
		t.Errorf("a speed in the step after the data: %s", got)
	}
}

// The speed is measured over the last few minutes of reports, from the
// same agent only, and needs at least 20 seconds of them (the REST API's
// progress, ported from the Unirea fork).
func TestProgressRate(t *testing.T) {
	var p liveProgress
	t0 := time.Date(2026, 11, 30, 22, 0, 0, 0, time.UTC)
	report := func(agent int64, done uint64, at time.Duration) {
		p.set(agent, []api.RunProgress{{RunID: 6, Done: done, Total: 1000 << 20}}, t0.Add(at))
	}
	rate := func(agent, run int64) (uint64, bool) {
		e, ok := p.get(agent, run)
		if !ok {
			return 0, false
		}
		return e.restRate()
	}
	report(1, 0, 0)
	report(1, 50<<20, 10*time.Second)
	if _, known := rate(1, 6); known {
		t.Fatal("rate after 10 s")
	}
	report(1, 120<<20, 30*time.Second)
	if r, known := rate(1, 6); !known || r != 4<<20 {
		t.Fatalf("rate: %d, want 4 MiB/s", r)
	}
	// Samples older than the window are left out; the first one (0 B) is
	// cut, so the speed is that of the kept ones.
	report(1, 50<<20+600<<20, 310*time.Second)
	if r, known := rate(1, 6); !known || r != 2<<20 {
		t.Fatalf("rate over the window: %d, want 2 MiB/s", r)
	}
	if _, ok := rate(2, 6); ok {
		t.Fatal("another agent's run is shown")
	}
	// Going back (the run started again) starts the history again.
	report(1, 10<<20, 320*time.Second)
	if _, known := rate(1, 6); known {
		t.Fatal("rate after going back")
	}
}

// A run that reports the same numbers for minutes keeps a known speed of
// 0: nothing went forward.
func TestProgressStalledRate(t *testing.T) {
	var p liveProgress
	t0 := time.Date(2026, 11, 30, 22, 0, 0, 0, time.UTC)
	p.set(1, []api.RunProgress{{RunID: 7, Done: 5 << 20, Total: 100 << 20}}, t0)
	p.set(1, []api.RunProgress{{RunID: 7, Done: 5 << 20, Total: 100 << 20}}, t0.Add(time.Minute))
	e, ok := p.get(1, 7)
	if !ok {
		t.Fatal("no entry")
	}
	if r, known := e.restRate(); !known || r != 0 {
		t.Fatalf("stalled run: known %v rate %d", known, r)
	}
}
