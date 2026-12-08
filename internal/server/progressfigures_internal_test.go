package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
)

func TestProgressStage(t *testing.T) {
	for _, c := range []struct {
		kind string
		p    api.RunProgress
		want string
	}{
		{api.KindBackup, api.RunProgress{Files: 40, Scanned: 1 << 20}, stageScanning},
		{api.KindBackup, api.RunProgress{Done: 1, Files: 40}, stageReading},
		{api.KindBackup, api.RunProgress{Done: 9, Stage: "locks", StageDone: 1, StageTotal: 3}, stageFinishing},
		{api.KindBackup, api.RunProgress{Done: 9, Stage: "locks-read", StageDone: 1}, stageFinishing},
		{api.KindImageBackup, api.RunProgress{Done: 5, Total: 10}, stageReading},
		{api.KindImageBackup, api.RunProgress{Done: 10, Total: 10}, stageFinishing},
		{api.KindVMBackup, api.RunProgress{VM: "web", VMsTotal: 3}, stageReading},
		{api.KindRestore, api.RunProgress{Done: 5, Total: 10}, stageRestoring},
		{api.KindVMRestore, api.RunProgress{Done: 10, Total: 10}, stageFinishing},
		{api.KindCopy, api.RunProgress{Stage: "copy-plan", StageDone: 1, StageTotal: 4}, stageComparing},
		{api.KindCopy, api.RunProgress{Done: 1, Total: 9, Stage: "copy"}, stageCopying},
		{api.KindRepoCheck, api.RunProgress{Done: 1, Total: 9}, stageChecking},
		{api.KindRepoRepair, api.RunProgress{Done: 1, Total: 9}, stageChecking},
		{api.KindVerify, api.RunProgress{Done: 1}, stageRunning},
	} {
		if got := progressStage(c.kind, c.p); got != c.want {
			t.Errorf("%s %+v: %s, want %s", c.kind, c.p, got, c.want)
		}
	}
}

// One computation for the run page and the REST API: unit, stage, speed
// and time left come out the same in both (0.72).
func TestProgressFiguresPageAndAPI(t *testing.T) {
	t0 := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	now := t0
	s := &Server{clock: func() time.Time { return now }}
	if err := s.loadTemplates(); err != nil {
		t.Fatal(err)
	}
	tpl, _ := s.page("en", "run")
	ctx := context.Background()
	show := func(r Run) string {
		t.Helper()
		p := s.withProgress(ctx, []Run{r})[0].Progress
		if p == nil {
			return ""
		}
		var b strings.Builder
		if err := tpl.ExecuteTemplate(&b, "runprog", p); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}

	// A disk image: 400 of 1000 MiB, then 60 MiB more a minute later.
	img := Run{ID: 1, AgentID: 7, Status: "running", Kind: api.KindImageBackup}
	s.live.set(7, []api.RunProgress{{RunID: 1, Done: 400 << 20, Total: 1000 << 20}}, now)
	a := s.apiProgressOf(ctx, img)
	if a == nil || a.Unit != "bytes" || a.Stage != "reading" || a.Percent == nil || *a.Percent != 40 || a.SpeedPerS != 0 || a.SecondsLeft != nil || !a.ReportedAt.Equal(t0) {
		t.Fatalf("first report: %+v", a)
	}
	now = now.Add(time.Minute)
	s.live.set(7, []api.RunProgress{{RunID: 1, Done: 460 << 20, Total: 1000 << 20}}, now)
	a = s.apiProgressOf(ctx, img)
	if a == nil || a.SpeedPerS != 1<<20 || a.SecondsLeft == nil || *a.SecondsLeft != 540 || *a.Percent != 46 {
		t.Fatalf("a minute later: %+v", a)
	}
	if got := show(img); !strings.Contains(got, "1.0 MiB/s") || !strings.Contains(got, "about 9 min left") {
		t.Errorf("page: %s", got)
	}
	// All read: finishing, no speed and no time left.
	now = now.Add(time.Minute)
	s.live.set(7, []api.RunProgress{{RunID: 1, Done: 1000 << 20, Total: 1000 << 20}}, now)
	if a = s.apiProgressOf(ctx, img); a.Stage != "finishing" || a.SpeedPerS != 0 || a.SecondsLeft != nil || *a.Percent != 100 {
		t.Errorf("all read: %+v", a)
	}
	if got := show(img); strings.Contains(got, "B/s") || strings.Contains(got, " left") {
		t.Errorf("page after all read: %s", got)
	}

	// A data check counts packs: packs per second in the API, per minute
	// and the time left on the page.
	chk := Run{ID: 2, AgentID: 7, Status: "running", Kind: api.KindRepoCheck}
	s.live.set(7, []api.RunProgress{{RunID: 2, Done: 100, Total: 1300}}, now)
	now = now.Add(2 * time.Minute)
	s.live.set(7, []api.RunProgress{{RunID: 2, Done: 340, Total: 1300}}, now)
	a = s.apiProgressOf(ctx, chk)
	if a == nil || a.Unit != "packs" || a.Stage != "checking" || a.SpeedPerS != 2 || a.SecondsLeft == nil || *a.SecondsLeft != 480 {
		t.Fatalf("data check: %+v", a)
	}
	if got := show(chk); !strings.Contains(got, "Data packs checked: 340 / 1300") || !strings.Contains(got, "120 data packs per minute") || !strings.Contains(got, "about 8 min left") || strings.Contains(got, "B/s") {
		t.Errorf("data check page: %s", got)
	}

	// A file backup that has only gone through unchanged files so far.
	fb := Run{ID: 3, AgentID: 7, Status: "running", Kind: api.KindBackup}
	s.live.set(7, []api.RunProgress{{RunID: 3, Files: 25, Scanned: 9 << 20}}, now)
	if a = s.apiProgressOf(ctx, fb); a == nil || a.Stage != "scanning" || a.Count != 25 || a.CountUnit != "files" || a.Percent != nil || a.Total != 0 {
		t.Errorf("scanning: %+v", a)
	}

	// No progress for a run that is not running, nor from another agent
	// (0.71 X5).
	if a := s.apiProgressOf(ctx, Run{ID: 1, AgentID: 7, Status: "success", Kind: api.KindImageBackup}); a != nil {
		t.Errorf("finished run: %+v", a)
	}
	if a := s.apiProgressOf(ctx, Run{ID: 1, AgentID: 8, Status: "running", Kind: api.KindImageBackup}); a != nil {
		t.Errorf("another agent's report: %+v", a)
	}
}
