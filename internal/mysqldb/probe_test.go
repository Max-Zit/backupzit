package mysqldb

import "testing"

// #119: with the binary log off the probe's last column is empty, so the row
// ends with a tab; it is three columns all the same.
func TestParseProbe(t *testing.T) {
	for _, c := range []struct {
		out, version, base string
		logBin, bad        bool
	}{
		{out: "10.6.17-MariaDB-1:10.6.17+maria~deb10\t0\t\n", version: "10.6.17-MariaDB-1:10.6.17+maria~deb10"},
		{out: "8.0.40\t1\t/var/lib/mysql/binlog\n", version: "8.0.40", logBin: true, base: "/var/lib/mysql/binlog"},
		{out: "8.0.40\t1\t/var/lib/mysql/binlog\r\n", version: "8.0.40", logBin: true, base: "/var/lib/mysql/binlog"},
		{out: "10.11.6-MariaDB\t0\t", version: "10.11.6-MariaDB"},
		{out: "10.6.17\t0\n", bad: true},
		{out: "", bad: true},
		{out: "ERROR 1045 (28000): Access denied\n", bad: true},
	} {
		v, lb, base, err := parseProbe(c.out)
		if (err != nil) != c.bad || v != c.version || lb != c.logBin || base != c.base {
			t.Errorf("%q: %q %v %q %v", c.out, v, lb, base, err)
		}
	}
}
