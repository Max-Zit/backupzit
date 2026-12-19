package mysqldb

import "testing"

// B10: binary logs keep their order past mysql-bin.999999.
func TestBinlogOrder(t *testing.T) {
	if !binlogLess("mysql-bin.999999", "mysql-bin.1000000") || binlogLess("mysql-bin.1000000", "mysql-bin.999999") {
		t.Error("999999 before 1000000")
	}
	if !binlogLess("mysql-bin.000009", "mysql-bin.000010") || binlogLess("mysql-bin.000010", "mysql-bin.000010") {
		t.Error("plain order")
	}
	if got := nextBinlog("mysql-bin.999999"); got != "mysql-bin.1000000" {
		t.Errorf("next after 999999: %s", got)
	}
}

// D4: the replay takes the binary logs after the .999999 -> .1000000
// rollover too.
func TestBinlogsFromRollover(t *testing.T) {
	got := binlogsFrom([]string{"mysql-bin.999998", "mysql-bin.999999", "mysql-bin.1000000", "mysql-bin.1000001"}, "mysql-bin.999999")
	want := []string{"mysql-bin.999999", "mysql-bin.1000000", "mysql-bin.1000001"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}
