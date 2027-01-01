package server_test

import (
	"io"
	"log/slog"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/server"
	"github.com/max-zit/backupzit/internal/testutil"
)

// A daily report of the late evening that could not be sent goes out after
// midnight, for its own day; the next one begins with tries of its own.
func TestDailyReportAfterMidnight(t *testing.T) {
	x := newFixF(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := l.Addr().String()
	l.Close()
	srv, err := testutil.StartSMTPServer()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	n := server.NewNotifier(x.store, slog.New(slog.NewTextHandler(io.Discard, nil)), func() string { return "" })
	at := func(addr string, now time.Time) server.ReportSchedule {
		t.Helper()
		host, port, _ := net.SplitHostPort(addr)
		p, _ := strconv.Atoi(port)
		if err := x.store.SetSetting(x.ctx, "email", server.EmailSettings{Enabled: true, Host: host, Port: p, Security: "none", From: "b@example.com", To: []string{"it@example.com"}}); err != nil {
			t.Fatal(err)
		}
		n.Reports(x.ctx, now)
		list, err := x.store.ListReportSchedules(x.ctx)
		if err != nil || len(list) != 1 {
			t.Fatal(list, err)
		}
		return list[0]
	}
	day := func(d, hour, minute int) time.Time { return time.Date(2027, 3, d, hour, minute, 0, 0, time.Local) }
	x.exec(t, `INSERT INTO report_schedules(name, frequency, hour, last_period) VALUES('Evening','daily',22,'daily:2027-03-08')`)
	if s := at(dead, day(10, 21, 0)); s.Failures != 0 {
		t.Fatalf("before its hour: %+v", s)
	}
	if s := at(dead, day(10, 23, 50)); s.Failures != 1 {
		t.Fatalf("first try: %+v", s)
	}
	if s := at(dead, day(11, 0, 1)); s.Failures != 2 || s.LastPeriod != "daily:2027-03-08" {
		t.Errorf("second try after midnight: %+v", s)
	}
	if s := at(srv.Addr, day(11, 0, 20)); s.Failures != 0 || s.LastPeriod != "daily:2027-03-09" || len(srv.Messages()) != 1 {
		t.Errorf("sent after midnight: %+v, %d emails", s, len(srv.Messages()))
	}
	if s := at(srv.Addr, day(11, 12, 0)); s.LastPeriod != "daily:2027-03-09" || len(srv.Messages()) != 1 {
		t.Errorf("before the next one: %+v, %d emails", s, len(srv.Messages()))
	}
	// A whole day without a mail server: the next report is due, and starts anew.
	for _, now := range []time.Time{day(11, 22, 0), day(11, 22, 6), day(11, 22, 30), day(11, 23, 30), day(12, 1, 0), day(12, 4, 0), day(12, 9, 0)} {
		at(dead, now)
	}
	s := at(dead, day(12, 22, 0))
	if s.Failures != 1 || s.RetryAt == nil || !s.RetryAt.Equal(day(12, 22, 5)) {
		t.Errorf("the next period took the tries over: %+v", s)
	}
	if s := at(srv.Addr, day(12, 22, 6)); s.LastPeriod != "daily:2027-03-11" || len(srv.Messages()) != 2 {
		t.Errorf("next period: %+v, %d emails", s, len(srv.Messages()))
	}
}
