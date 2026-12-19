//go:build linux

package mysqldb

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// GTIDs end to end with a real MySQL server with gtid_mode=ON and the
// binary log on: it runs only as root with BACKUPZIT_MYSQL_E2E=1, because
// it creates and drops the databases bzgtid_src and bzgtid_dst. A "replace"
// restore onto the original server loads (the dump carries no GTID set),
// and a point-in-time restore under a new name replays the changes made
// after the dump (the server would skip them as already executed if the
// replay kept their GTIDs).
func TestGTIDEndToEnd(t *testing.T) {
	if os.Getenv("BACKUPZIT_MYSQL_E2E") != "1" {
		t.Skip("set BACKUPZIT_MYSQL_E2E=1 on a machine with MySQL (gtid_mode=ON, log_bin on; as root) to run")
	}
	ctx := context.Background()
	s, err := Open(ctx)
	if err != nil {
		t.Skipf("no MySQL server: %v", err)
	}
	if !s.gtidOn() || !s.LogBin {
		t.Skipf("needs MySQL with GTIDs and the binary log (MariaDB=%v gtid_mode=%q log_bin=%v)", s.MariaDB, s.GTIDMode, s.LogBin)
	}
	WorkDir = t.TempDir()
	q := func(sql string) string {
		t.Helper()
		out, err := s.Query(ctx, sql)
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return out
	}
	q("DROP DATABASE IF EXISTS bzgtid_src")
	q("DROP DATABASE IF EXISTS bzgtid_dst")
	t.Cleanup(func() {
		_, _ = s.Query(ctx, "DROP DATABASE IF EXISTS bzgtid_src")
		_, _ = s.Query(ctx, "DROP DATABASE IF EXISTS bzgtid_dst")
	})
	q("CREATE DATABASE bzgtid_src")
	q("CREATE TABLE bzgtid_src.t (id INT PRIMARY KEY)")
	q("INSERT INTO bzgtid_src.t VALUES (1), (2)")
	be, err := backend.OpenLocal(filepath.Join(t.TempDir(), "repo"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be, repo.Password("e2e"))
	if err != nil {
		t.Fatal(err)
	}
	full, _, err := BackupToRepo(ctx, r, BackupOptions{Databases: []string{"bzgtid_src"}, Kind: "full", PITR: true})
	if err != nil {
		t.Fatal(err)
	}
	q("INSERT INTO bzgtid_src.t VALUES (3)")
	prev, from := StoredState([]*repo.Snapshot{full})
	logs, _, err := BackupToRepo(ctx, r, BackupOptions{Kind: "log", PITR: true, Previous: prev, From: from})
	if err != nil || logs == nil {
		t.Fatalf("log backup: %v %v", logs, err)
	}
	if _, err := RestoreFromRepo(ctx, r, full, nil, RestoreOptions{Database: "bzgtid_src", Replace: true}); err != nil {
		t.Fatalf("replace on the original server: %v", err)
	}
	if got := q("SELECT COUNT(*) FROM bzgtid_src.t"); got != "2" {
		t.Errorf("after replace: %s rows, want 2", got)
	}
	n, err := RestoreFromRepo(ctx, r, full, []*repo.Snapshot{logs}, RestoreOptions{Database: "bzgtid_src", Target: "bzgtid_dst", PointInTime: true})
	if err != nil || n == 0 {
		t.Fatalf("point-in-time restore: %d logs, %v", n, err)
	}
	if got := q("SELECT COUNT(*) FROM bzgtid_dst.t"); got != "3" {
		t.Errorf("after replay: %s rows, want 3 (the replay was skipped)", got)
	}
}
