package mysqldb

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// The names come from the server; whoever controls it must not choose which
// file the agent (root) writes (0.84, A2).
func TestBinlogNames(t *testing.T) {
	const base = "/var/lib/mysql/binlog"
	for n, ok := range map[string]bool{"binlog.000001": true, "binlog.1000000": true, "../../etc/cron.d/x.000001": false, "binlog.": false,
		"binlog.00a": false, "/etc/passwd": false, "other.000001": false, "binlog.000001/..": false, "": false} {
		if validBinlogName(n, base) != ok {
			t.Errorf("%q: %v", n, !ok)
		}
	}
	if validBinlogName(".000001", "") {
		t.Error("no base name")
	}
	if runtime.GOOS == "windows" {
		return
	}
	dir := t.TempDir()
	src, victim, link := filepath.Join(dir, "src"), filepath.Join(dir, "victim"), filepath.Join(dir, "link")
	for _, p := range []string{src, victim} {
		if err := os.WriteFile(p, []byte(p), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(victim, link); err != nil {
		t.Fatal(err)
	}
	if copyFile(src, link) == nil || copyFile(link, filepath.Join(dir, "new")) == nil || copyFile(src, victim) == nil {
		t.Error("a link was followed or a file overwritten")
	}
	if err := copyFile(src, filepath.Join(dir, "copy")); err != nil {
		t.Error(err)
	}
}
