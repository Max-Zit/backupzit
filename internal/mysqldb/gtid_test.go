package mysqldb

import (
	"io"
	"slices"
	"strings"
	"testing"
)

// MySQL with GTIDs gets --set-gtid-purged=OFF and --skip-gtids; MariaDB
// and MySQL without GTIDs stay as they were.
func TestGTIDOn(t *testing.T) {
	for _, c := range []struct {
		s    Server
		want bool
	}{
		{Server{GTIDMode: "ON"}, true},
		{Server{GTIDMode: "ON_PERMISSIVE"}, true},
		{Server{GTIDMode: "OFF_PERMISSIVE"}, true},
		{Server{GTIDMode: "OFF"}, false},
		{Server{GTIDMode: ""}, false},
		{Server{MariaDB: true, GTIDMode: "ON"}, false},
	} {
		if got := c.s.gtidOn(); got != c.want {
			t.Errorf("MariaDB=%v gtid_mode=%q: %v, want %v", c.s.MariaDB, c.s.GTIDMode, got, c.want)
		}
	}
	got := withGTIDPurgedOff(dataDumpArgs("shop", []string{"log"}, true, false, false))
	want := []string{"--single-transaction", "--routines", "--events", "--triggers", "--hex-blob", "--default-character-set=utf8mb4",
		"--source-data=2", "--ignore-table=shop.log", "--set-gtid-purged=OFF", "--", "shop"}
	if !slices.Equal(got, want) {
		t.Errorf("data args %q", got)
	}
	got = withGTIDPurgedOff(schemaDumpArgs("shop", []string{"--x"}))
	if i := slices.Index(got, "--set-gtid-purged=OFF"); i < 0 || got[i+1] != "--" || got[len(got)-1] != "--x" {
		t.Errorf("schema args %q", got)
	}
}

// Dumps made before on a GTID server load without their
// SET @@GLOBAL.GTID_PURGED statements (one per pass, the set over several
// lines); everything else passes unchanged, long lines included.
func TestGTIDPurgedFilter(t *testing.T) {
	long := "INSERT INTO `t` VALUES ('" + strings.Repeat("x", 200<<10) + "');\n"
	in := "-- MySQL dump\n" +
		"SET @@GLOBAL.GTID_PURGED=/*!80000 '+'*/ '3e11fa47-71ca-11e1-9e33-c80aa9429562:1-5,\n" +
		"4e11fa47-71ca-11e1-9e33-c80aa9429562:1-9';\n" +
		"CREATE TABLE `a` (id int);\n" +
		"SET @@GLOBAL.GTID_PURGED='3e11fa47-71ca-11e1-9e33-c80aa9429562:1-5';\r\n" +
		long +
		"-- SET @@GLOBAL.GTID_PURGED= stays in a comment\n" +
		"-- Dump completed"
	want := "-- MySQL dump\n" +
		"CREATE TABLE `a` (id int);\n" +
		long +
		"-- SET @@GLOBAL.GTID_PURGED= stays in a comment\n" +
		"-- Dump completed"
	out, err := io.ReadAll(newGTIDPurgedFilter(strings.NewReader(in)))
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != want {
		t.Errorf("filtered dump differs (%d bytes, want %d)", len(out), len(want))
	}
}
