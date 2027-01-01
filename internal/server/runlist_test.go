package server_test

import (
	"context"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/server"
	"github.com/max-zit/backupzit/internal/testutil"
)

// Lists of runs do not load what only the page of a run shows, and leave large
// results out when they get too large together.
func TestRunListsStaySmall(t *testing.T) {
	x := newFixF(t)
	defer server.SetListLimits(1<<20, 10<<20)()
	job, err := x.store.CreateJob(x.ctx, server.Job{AgentID: x.agentID, TargetID: x.target, Name: "files", Paths: []string{"/data"}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	// Five backups with 300 KB of statistics and details each.
	x.exec(t, `INSERT INTO runs(agent_id, job_id, kind, trigger, status, repo_url, target_id, snapshot_id, queued_at, started_at, finished_at, stats, details, errors, message)
		SELECT $1,$2,'backup','manual','success','r',$3,'aa',now(),now(),now(), jsonb_build_object('files',3,'bytes_stored',5,'x',repeat('s',300000)),
			jsonb_build_object('x',repeat('d',300000)), ARRAY['short'], repeat('m',5000) FROM generate_series(1,5)`, x.agentID, job, x.target)
	runs, err := x.store.ListRuns(x.ctx, server.RunFilter{JobID: job})
	if err != nil || len(runs) != 5 {
		t.Fatalf("%d runs, %v", len(runs), err)
	}
	full := 0
	for _, r := range runs {
		if len(r.Details) != 0 {
			t.Errorf("run %d: %d bytes of details in a list", r.ID, len(r.Details))
		}
		if len(r.Stats) > 0 {
			full++
		}
		// A run that is not whole says so.
		want := 1
		if len(r.Stats) == 0 {
			want = 2
		}
		if len(r.Errors) != want || r.Errors[0] != "short" {
			t.Errorf("run %d: errors %q", r.ID, r.Errors)
		}
	}
	if full != 3 {
		t.Errorf("%d of 5 runs with statistics, want the 3 there is room for", full)
	}
	if one, err := x.store.GetRun(x.ctx, runs[0].ID); err != nil || len(one.Details) < 300000 || len(one.Stats) < 300000 {
		t.Errorf("the run itself: %d, %d bytes, %v", len(one.Details), len(one.Stats), err)
	}
	p, _ := server.ResolvePeriod("today", "", "", time.Now())
	rep, err := x.store.BuildReport(x.ctx, p, server.ReportFilter{})
	if err != nil || rep.Backups != 5 || rep.BytesStored != 25 {
		t.Fatalf("report: %+v %v", rep, err)
	}
	for _, r := range rep.Runs {
		if n := len(r.Stats) + len(r.Details) + len(r.Message); n > 3000 {
			t.Errorf("a run of the report takes %d bytes", n)
		}
	}
	admin := newClient(t, x.env)
	admin.login("admin", "admin-pass-123")
	if code, _, page := admin.do("GET", "/calendar", nil); code != 200 || !strings.Contains(page, "×5") {
		t.Errorf("calendar: %d", code)
	}
}

// A scheduled report that cannot be sent waits longer and longer, also when the
// console ended while it was made, and the dashboard says so.
func TestScheduledReportWaitsAfterFailure(t *testing.T) {
	x := newFixF(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := l.Addr().String()
	l.Close()
	mail := func(addr string) {
		host, port, _ := net.SplitHostPort(addr)
		p, _ := strconv.Atoi(port)
		if err := x.store.SetSetting(x.ctx, "email", server.EmailSettings{Enabled: true, Host: host, Port: p, Security: "none", From: "b@example.com", To: []string{"it@example.com"}}); err != nil {
			t.Fatal(err)
		}
	}
	mail(dead)
	x.exec(t, `INSERT INTO report_schedules(name, frequency, hour) VALUES('Weekly one','weekly',0)`)
	n := server.NewNotifier(x.store, slog.New(slog.NewTextHandler(io.Discard, nil)), func() string { return "" })
	sched := func() server.ReportSchedule {
		list, err := x.store.ListReportSchedules(x.ctx)
		if err != nil || len(list) != 1 {
			t.Fatal(list, err)
		}
		return list[0]
	}
	// At noon, so that the tries below stay within one week's report.
	now := time.Now()
	now = time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, time.Local)
	now = now.AddDate(0, 0, -((int(now.Weekday()) + 6) % 7)) // Monday
	n.Reports(x.ctx, now)
	if s := sched(); s.Failures != 1 || s.LastError == "" || s.RetryAt == nil || !s.RetryAt.Equal(now.Add(5*time.Minute)) {
		t.Fatalf("after the first failure: %+v", s)
	}
	n.Reports(x.ctx, now.Add(20*time.Second))
	if s := sched(); s.Failures != 1 {
		t.Errorf("tried again at once: %d", s.Failures)
	}
	n.Reports(x.ctx, now.Add(6*time.Minute))
	if s := sched(); s.Failures != 2 || !s.RetryAt.Equal(now.Add(21*time.Minute)) {
		t.Errorf("second failure: %+v", s)
	}
	admin := newClient(t, x.env)
	admin.login("admin", "admin-pass-123")
	if _, _, page := admin.do("GET", "/", nil); !strings.Contains(page, "Report Weekly one") || !strings.Contains(page, "could not be sent (2 tries)") {
		t.Error("the dashboard does not name the report")
	}
	// A console that is stopped takes its try back.
	ctx, cancel := context.WithCancel(x.ctx)
	cancel()
	n.Reports(ctx, now.Add(4*time.Hour))
	if s := sched(); s.Failures != 2 {
		t.Errorf("a stop counted as a failure: %+v", s)
	}
	srv, err := testutil.StartSMTPServer()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	mail(srv.Addr)
	n.Reports(x.ctx, now.Add(5*time.Hour))
	if s := sched(); s.Failures != 0 || s.LastError != "" || len(srv.Messages()) != 1 {
		t.Errorf("after it was sent: %+v, %d emails", s, len(srv.Messages()))
	}
	for i, want := range []time.Duration{5, 15, 30, 60, 120, 240, 480, 720, 720} {
		if got := server.ReportRetry(i + 1); got != want*time.Minute {
			t.Errorf("after %d failures: %s", i+1, got)
		}
	}
}
