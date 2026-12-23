//go:build linux

package mysqldb

import (
	"context"
	"os"
	"path/filepath"
	"strings"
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

// V1 of 0.80 with a real server (MySQL or MariaDB, binary log on, any GTID
// mode): replaying the logs into a copy or in place never touches another
// database, also when a logged statement names it. As root with
// BACKUPZIT_MYSQL_E2E=1; creates and drops the databases bzv1_*.
func TestReplayStaysInTarget(t *testing.T) {
	if os.Getenv("BACKUPZIT_MYSQL_E2E") != "1" {
		t.Skip("set BACKUPZIT_MYSQL_E2E=1 on a machine with MySQL/MariaDB (log_bin on; as root) to run")
	}
	ctx := context.Background()
	s, err := Open(ctx)
	if err != nil || !s.LogBin {
		t.Skipf("no server with a binary log: %v", err)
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
	drop := func() {
		for _, db := range []string{"bzv1_shop", "bzv1_copy", "bzv1_other", "bzv1xcopy"} {
			_, _ = s.Query(ctx, "DROP DATABASE IF EXISTS "+db)
		}
		_, _ = s.Query(ctx, "DROP USER IF EXISTS 'bzv1_app'@'localhost'")
	}
	drop()
	t.Cleanup(drop)
	q("CREATE DATABASE bzv1_shop; CREATE DATABASE bzv1_other; CREATE TABLE bzv1_shop.sessions (id INT PRIMARY KEY); CREATE TABLE bzv1_shop.orders (id INT PRIMARY KEY); CREATE TABLE bzv1_other.t (id INT PRIMARY KEY); INSERT INTO bzv1_shop.sessions VALUES (1); INSERT INTO bzv1_shop.orders VALUES (1); INSERT INTO bzv1_other.t VALUES (1)")
	be, err := backend.OpenLocal(filepath.Join(t.TempDir(), "repo"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be, repo.Password("e2e"))
	if err != nil {
		t.Fatal(err)
	}
	backup := func(o BackupOptions) *repo.Snapshot {
		t.Helper()
		sn, problems, err := BackupToRepo(ctx, r, o)
		if err != nil || sn == nil {
			t.Fatalf("backup: %v %v", problems, err)
		}
		return sn
	}
	full := backup(BackupOptions{Databases: []string{"bzv1_shop"}, Kind: "full", PITR: true})
	// Changes that a replay may repeat: rows, DDL, a view, an account.
	q("USE bzv1_shop; INSERT INTO orders VALUES (2); ALTER TABLE orders ADD COLUMN note VARCHAR(20); CREATE VIEW v AS SELECT id FROM orders; CREATE USER 'bzv1_app'@'localhost' IDENTIFIED BY 'Old-pass_1'; GRANT SELECT ON bzv1_shop.* TO 'bzv1_app'@'localhost'")
	q("DROP USER 'bzv1_app'@'localhost'")
	prev, from := StoredState([]*repo.Snapshot{full})
	log1 := backup(BackupOptions{Kind: "log", PITR: true, Previous: prev, From: from})

	restore := func(o RestoreOptions, logs ...*repo.Snapshot) (string, error) {
		note := ""
		o.Database, o.PointInTime, o.Note = "bzv1_shop", true, func(s string) { note = s }
		_, err := RestoreFromRepo(ctx, r, full, logs, o)
		if left := q("SELECT COUNT(*) FROM mysql.user WHERE user LIKE 'bzr\\_%'"); left != "0" {
			t.Errorf("%s temporary accounts left", left)
		}
		return note, err
	}
	note, err := restore(RestoreOptions{Target: "bzv1_copy"}, log1)
	if err != nil {
		t.Fatalf("restore into a copy: %v", err)
	}
	if got := q("SELECT COUNT(*) FROM bzv1_copy.v"); got != "2" {
		t.Errorf("the copy has %s orders", got)
	}
	if q("SELECT COUNT(*) FROM mysql.user WHERE user='bzv1_app'") != "0" || note == "" {
		t.Errorf("an old account came back, note %q", note)
	}
	// Now statements that name a database themselves.
	q("USE bzv1_shop; TRUNCATE TABLE bzv1_shop.sessions; TRUNCATE TABLE bzv1_other.t; INSERT INTO orders (id) VALUES (3)")
	q("INSERT INTO bzv1_shop.sessions VALUES (7); INSERT INTO bzv1_other.t VALUES (7)")
	prev, from = StoredState([]*repo.Snapshot{full, log1})
	log2 := backup(BackupOptions{Kind: "log", PITR: true, Previous: prev, From: from})
	live := func(when string) {
		t.Helper()
		if a, b := q("SELECT GROUP_CONCAT(id) FROM bzv1_shop.sessions"), q("SELECT GROUP_CONCAT(id) FROM bzv1_other.t"); a != "7" || b != "7" {
			t.Fatalf("%s: live databases changed: sessions %q, other %q", when, a, b)
		}
	}
	q("DROP DATABASE bzv1_copy")
	if _, err := restore(RestoreOptions{Target: "bzv1_copy"}, log1, log2); err == nil || !strings.Contains(err.Error(), "names the original database") {
		t.Errorf("a copy that misses a change: %v", err)
	}
	live("restore into a copy")
	if note, err = restore(RestoreOptions{Replace: true}, log1, log2); err != nil {
		t.Fatalf("restore in place: %v", err)
	}
	t.Logf("in place: %s", note)
	if s.BinlogFormat == "ROW" {
		live("restore in place")
	} else if !strings.Contains(note, "binlog_format=ROW") || q("SELECT GROUP_CONCAT(id) FROM bzv1_other.t") != "7" {
		t.Errorf("format %s: note %q", s.BinlogFormat, note)
	}
	if got := q("SELECT GROUP_CONCAT(id ORDER BY id) FROM bzv1_shop.orders"); got != "1,2,3" {
		t.Errorf("orders after the restore in place: %s", got)
	}
}
