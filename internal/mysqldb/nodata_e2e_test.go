//go:build linux

package mysqldb

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// #145 end to end with a real MariaDB/MySQL server: it runs only where the
// agent would (as root, the server on the local socket) and with
// BACKUPZIT_MYSQL_E2E=1, because it creates and drops the databases
// bz145_src and bz145_dst. A partitioned table with a trigger, backed up
// without data, comes back empty but with its partitions and trigger; the
// other table keeps its rows; a view of the empty table still loads.
func TestNoDataEndToEnd(t *testing.T) {
	if os.Getenv("BACKUPZIT_MYSQL_E2E") != "1" {
		t.Skip("set BACKUPZIT_MYSQL_E2E=1 on a machine with MariaDB/MySQL (as root) to run")
	}
	ctx := context.Background()
	s, err := Open(ctx)
	if err != nil {
		t.Skipf("no MariaDB/MySQL server: %v", err)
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
	q("DROP DATABASE IF EXISTS bz145_src")
	q("DROP DATABASE IF EXISTS bz145_dst")
	t.Cleanup(func() {
		_, _ = s.Query(ctx, "DROP DATABASE IF EXISTS bz145_src")
		_, _ = s.Query(ctx, "DROP DATABASE IF EXISTS bz145_dst")
	})
	q("CREATE DATABASE bz145_src")
	q("CREATE TABLE bz145_src.orders (id INT PRIMARY KEY, note VARCHAR(20))")
	q("CREATE TABLE bz145_src.sessions (id INT NOT NULL, d DATE NOT NULL, PRIMARY KEY (id, d)) PARTITION BY RANGE (YEAR(d)) (PARTITION p1 VALUES LESS THAN (2026), PARTITION p2 VALUES LESS THAN MAXVALUE)")
	q("CREATE TABLE bz145_src.audit (id INT)")
	q("CREATE TRIGGER bz145_src.sess_ai AFTER INSERT ON bz145_src.sessions FOR EACH ROW INSERT INTO audit VALUES (NEW.id)")
	q("CREATE VIEW bz145_src.recent AS SELECT id FROM bz145_src.sessions")
	q("INSERT INTO bz145_src.orders VALUES (1, 'a'), (2, 'b')")
	q("INSERT INTO bz145_src.sessions VALUES (1, '2025-01-01'), (2, '2026-06-01')")

	be, err := backend.OpenLocal(filepath.Join(t.TempDir(), "repo"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be, repo.Password("e2e"))
	if err != nil {
		t.Fatal(err)
	}
	sn, problems, err := BackupToRepo(ctx, r, BackupOptions{Databases: []string{"bz145_src"}, Kind: "full",
		NoData: []string{"bz145_src.sess*", "bz145_src.recent", "nope.*"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(problems) != 2 || !strings.Contains(strings.Join(problems, ";"), "nope.*") {
		t.Errorf("problems %q: want the view pattern and nope.* as matching no table", problems)
	}
	if got := DataExcluded(sn, "bz145_src"); !slices.Equal(got, []string{"sessions"}) {
		t.Errorf("DataExcluded %v", got)
	}
	// Back under the original name: the trigger above is named with its
	// database (bz145_src.sess_ai), which a dump keeps, so it can only be
	// loaded where it came from.
	q("DROP DATABASE bz145_src")
	if _, err := RestoreFromRepo(ctx, r, sn, nil, RestoreOptions{Database: "bz145_src"}); err != nil {
		t.Fatal(err)
	}
	if got := q("SELECT COUNT(*) FROM bz145_src.orders"); got != "2" {
		t.Errorf("orders: %s rows", got)
	}
	if got := q("SELECT COUNT(*) FROM bz145_src.sessions"); got != "0" {
		t.Errorf("sessions: %s rows, want none", got)
	}
	if got := q("SELECT COUNT(*) FROM information_schema.partitions WHERE table_schema='bz145_src' AND table_name='sessions' AND partition_name IS NOT NULL"); got != "2" {
		t.Errorf("sessions partitions: %s", got)
	}
	if got := q("SELECT COUNT(*) FROM information_schema.triggers WHERE trigger_schema='bz145_src' AND trigger_name='sess_ai'"); got != "1" {
		t.Errorf("trigger: %s", got)
	}
	if got := q("SELECT COUNT(*) FROM information_schema.views WHERE table_schema='bz145_src' AND table_name='recent'"); got != "1" {
		t.Errorf("view: %s", got)
	}
	// Binary logs are never replayed into the empty tables.
	if _, err := RestoreFromRepo(ctx, r, sn, nil, RestoreOptions{Database: "bz145_src", Target: "bz145_dst", Replace: true, PointInTime: true}); err == nil {
		t.Error("point-in-time restore of a dump without data accepted")
	}
	if _, _, err := BackupToRepo(ctx, r, BackupOptions{Kind: "full", PITR: true, NoData: []string{"bz145_src.sessions"}}); err == nil {
		t.Error("tables without data together with binary log backups accepted")
	}
}
