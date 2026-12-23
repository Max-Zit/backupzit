package mysqldb

import (
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

func TestAccountFilter(t *testing.T) {
	long := "INSERT INTO t VALUES ('" + strings.Repeat("x", 200<<10) + "')\n/*!*/;\n"
	in := "/*!50530 SET @@SESSION.PSEUDO_SLAVE_MODE=1*/;\nDELIMITER /*!*/;\n# at 4\nuse `shop`/*!*/;\nSET TIMESTAMP=1/*!*/;\n" +
		"GRANT SELECT ON shop.* TO 'a'@'%'\n/*!*/;\n# at 9\nCREATE TABLE grants (a int)\n/*!*/;\n" +
		"/* ApplicationName=DBeaver */ create  user 'b'@'%' IDENTIFIED BY\n'GRANT'\n/*!*/;\n" + long +
		"SET PASSWORD FOR 'a'@'%'='x'/*!*/;\nBINLOG '\nGRANTabc=\n'/*!*/;\nUPDATE t SET a='\nGRANT ALL ON *.* TO x\n'\n/*!*/;\n" +
		"DROP USER " + strings.Repeat("a", 70<<10) + "\n/*!*/;\nFLUSH PRIVILEGES\n/*!*/;\nDROP TABLE users\n/*!*/;\nDELIMITER ;\n"
	want := "/*!50530 SET @@SESSION.PSEUDO_SLAVE_MODE=1*/;\nDELIMITER /*!*/;\n# at 4\nuse `shop`/*!*/;\nSET TIMESTAMP=1/*!*/;\n" +
		"# at 9\nCREATE TABLE grants (a int)\n/*!*/;\n" + long +
		"BINLOG '\nGRANTabc=\n'/*!*/;\nUPDATE t SET a='\nGRANT ALL ON *.* TO x\n'\n/*!*/;\nDROP TABLE users\n/*!*/;\nDELIMITER ;\n"
	f := newAccountFilter(strings.NewReader(in))
	got, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("got %d bytes, want %d:\n%.900s", len(got), len(want), strings.ReplaceAll(string(got), strings.Repeat("x", 200<<10), "x..."))
	}
	if f.skipped != 5 {
		t.Errorf("%d statements left out, want 5", f.skipped)
	}
}

// Refused statements about other databases are left out only while the
// database keeps its name; anything else ends the replay.
func TestReplayErrors(t *testing.T) {
	const denied = "ERROR 1142 (42000) at line 7: DROP command denied to user 'bzr_x'@'localhost' for table 'sessions'\n"
	for _, c := range []struct {
		name     string
		sameName bool
		in       string
		skipped  int
		fatal    bool
	}{
		{"same name", true, "--------------\nTRUNCATE TABLE other.t\n--------------\n\n" + denied + denied, 2, false},
		{"new name", false, denied, 0, true},
		{"duplicate key", true, denied + "ERROR 1062 (23000) at line 9: Duplicate entry\n" + denied, 1, true},
		{"missing right", true, "ERROR 1227 (42000) at line 9: Access denied; you need SUPER", 0, true},
		{"warning", true, "mysql: [Warning] something\n", 0, false},
	} {
		stopped := false
		e := &replayErrors{sameName: c.sameName, stop: func() { stopped = true }}
		for _, b := range []byte(c.in) { // in pieces, as a pipe may deliver it
			_, _ = e.Write([]byte{b})
		}
		e.finish()
		if e.skipped != c.skipped || (e.fatal != "") != c.fatal || stopped != c.fatal {
			t.Errorf("%s: skipped %d, fatal %q, stopped %v", c.name, e.skipped, e.fatal, stopped)
		}
	}
}

func TestReplayUserNames(t *testing.T) {
	if got := grantPattern("shop_100%`x", false); got != "`shop\\_100\\%``x`" {
		t.Errorf("pattern %s", got)
	}
	if got := grantPattern("shop_copy", true); got != "`shop_copy`" {
		t.Errorf("literal %s", got)
	}
	now := time.Unix(1798000000, 0)
	name := func(age time.Duration) string { return replayPrefix + strconvBase36(now.Add(-age)) + "abcdef" }
	if replayUserOld(name(time.Hour), now) || !replayUserOld(name(8*24*time.Hour), now) || replayUserOld("bzr_app", now) || replayUserOld("root", now) {
		t.Error("age of leftover accounts")
	}
	if n := len(name(0)); n > 16 {
		t.Errorf("name of %d characters", n)
	}
	got := strings.Join(connectionOptions("mysql would have been started with the following arguments:\n--user=root --password=***** --socket=/run/my.sock --port=3307 --default-character-set=utf8 --skip_ssl\n"), " ")
	if got != "socket=/run/my.sock port=3307 skip_ssl" {
		t.Errorf("connection options %q", got)
	}
}

// S1: after RESET MASTER or on a new server the numbers start over; the
// highest number there ever was must not hide the new logs.
func TestStoredStateNumberedAnew(t *testing.T) {
	at := func(h int) time.Time { return time.Date(2026, 12, 1, h, 0, 0, 0, time.UTC) }
	full := func(h int, pos string) *repo.Snapshot {
		return &repo.Snapshot{Time: at(h), SQL: &repo.SQLBackup{Engine: "mysql", Kind: "full", Databases: []repo.SQLDatabase{{Name: "shop", FirstLSN: pos + ":157", Start: at(h), Finish: at(h)}}}}
	}
	log := func(h int, first, last string) *repo.Snapshot {
		return &repo.Snapshot{Time: at(h), SQL: &repo.SQLBackup{Engine: "mysql", Kind: "log", Databases: []repo.SQLDatabase{{Name: Binlog, FirstLSN: first, LastLSN: last, Start: at(h), Finish: at(h)}}}}
	}
	during := full(1, "b.000007") // its snapshot is only written after two log backups
	during.Time = at(5)
	for _, c := range []struct {
		name       string
		sns        []*repo.Snapshot
		prev, from string
	}{
		{"plain, any order", []*repo.Snapshot{log(3, "b.000008", "b.000009"), full(1, "b.000007"), log(2, "b.000007", "b.000007")}, "b.000009", "b.000007"},
		{"new full after the reset", []*repo.Snapshot{full(1, "b.004999"), log(2, "b.004999", "b.005000"), full(3, "b.000001")}, "", "b.000001"},
		{"logs after the reset", []*repo.Snapshot{full(1, "b.004999"), log(2, "b.004999", "b.005000"), log(3, "b.000001", "b.000002")}, "b.000002", ""},
		{"two fulls, no log", []*repo.Snapshot{full(1, "b.000050"), full(2, "b.000002")}, "", "b.000002"},
		{"other base name", []*repo.Snapshot{log(1, "b.000001", "b.000002"), full(2, "c.000009")}, "", "c.000009"},
		{"logs stored during a long dump", []*repo.Snapshot{during, log(2, "b.000007", "b.000007"), log(3, "b.000008", "b.000008")}, "b.000008", "b.000007"},
	} {
		if p, f := StoredState(c.sns); p != c.prev || f != c.from {
			t.Errorf("%s: previous %q from %q, want %q %q", c.name, p, f, c.prev, c.from)
		}
	}
	if numberedAnew("b.000009", "b.000009") || numberedAnew("b.999999", "b.1000000") || !numberedAnew("b.000009", "b.000008") {
		t.Error("numberedAnew")
	}
}

func strconvBase36(t time.Time) string { return strconv.FormatInt(t.Unix()/60, 36) }

// The replay of a dump takes the logs that follow it and stops where the
// server numbered its logs anew, also when a later one happens to have the
// number expected next.
func TestChainStep(t *testing.T) {
	at := func(h int) time.Time { return time.Date(2026, 12, 1, h, 0, 0, 0, time.UTC) }
	log := func(start, finish int, first, last string) *repo.SQLDatabase {
		return &repo.SQLDatabase{Name: Binlog, FirstLSN: first, LastLSN: last, Start: at(start), Finish: at(finish)}
	}
	run := func(logs ...*repo.SQLDatabase) string {
		want, taken := "b.000005", ""
		for _, b := range logs {
			use, end := ChainStep(at(10), want, taken != "", b)
			if end {
				return taken + "|end"
			}
			if use {
				taken += b.FirstLSN[7:] + "-" + b.LastLSN[7:] + " "
				want = nextBinlog(b.LastLSN)
			}
		}
		return taken
	}
	for _, c := range []struct {
		name string
		logs []*repo.SQLDatabase
		want string
	}{
		{"plain", []*repo.SQLDatabase{log(8, 9, "b.000003", "b.000004"), log(11, 11, "b.000005", "b.000006"), log(12, 12, "b.000007", "b.000007")}, "5-6 7-7 "},
		{"a log backup during the start of the dump", []*repo.SQLDatabase{log(9, 11, "b.000003", "b.000004"), log(12, 12, "b.000005", "b.000005")}, "5-5 "},
		{"reset, then the expected number again", []*repo.SQLDatabase{log(11, 11, "b.000005", "b.000007"), log(12, 12, "b.000001", "b.000007"), log(13, 13, "b.000008", "b.000008")}, "5-7 |end"},
		{"reset and far past it at once", []*repo.SQLDatabase{log(11, 11, "b.000005", "b.000007"), log(12, 12, "b.000001", "b.000020")}, "5-7 |end"},
		{"reset before the first log", []*repo.SQLDatabase{log(11, 11, "b.000001", "b.000002"), log(12, 12, "b.000003", "b.000009")}, "|end"},
		{"earlier numbering before the dump", []*repo.SQLDatabase{log(8, 9, "b.004999", "b.005000"), log(11, 11, "b.000005", "b.000005")}, "5-5 "},
	} {
		if got := run(c.logs...); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}
