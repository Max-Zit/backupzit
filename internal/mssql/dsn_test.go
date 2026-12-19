package mssql

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/microsoft/go-mssqldb/msdsn"

	"github.com/max-zit/backupzit/internal/repo"
)

// #78: no deadline on reads and writes after the login. "connection
// timeout" is one in go-mssqldb, so a BACKUP DATABASE that ran longer than
// it on the server failed with "Pipe IO timed out".
func TestDSNHasNoReadDeadline(t *testing.T) {
	for _, host := range []string{"lpc:.", `np:\\.\pipe\sql\query`, "tcp:localhost"} {
		cfg, err := msdsn.Parse(dsn(host))
		if err != nil {
			t.Fatalf("%s: %v", host, err)
		}
		if cfg.ConnTimeout != 0 {
			t.Errorf("%s: connection timeout %v, want none", host, cfg.ConnTimeout)
		}
		if cfg.DialTimeout != 10*time.Second {
			t.Errorf("%s: dial timeout %v, want 10 s", host, cfg.DialTimeout)
		}
		if cfg.Encryption != msdsn.EncryptionDisabled {
			t.Errorf("%s: encryption %v, want disabled", host, cfg.Encryption)
		}
	}
}

// The permission hint names the SYSTEM account as SQL Server knows it.
func TestPermissionHintNamesSystem(t *testing.T) {
	err := permissionHint(errors.New("mssql: Login failed for user"))
	if err == nil || !strings.Contains(err.Error(), "ADD MEMBER ["+systemAccount()+"]") || systemAccount() == "" {
		t.Fatalf("hint %v (account %q)", err, systemAccount())
	}
}

// A log backup that does not start where the job's stored log chain
// ends is reported (a log backup was lost after the log was truncated);
// one that continues the chain is not.
func TestLogChainGap(t *testing.T) {
	sns := []*repo.Snapshot{
		{SQL: &repo.SQLBackup{Kind: "full", Databases: []repo.SQLDatabase{{Name: "Shop", FirstLSN: "100", LastLSN: "900000000000000001"}}}},
		{SQL: &repo.SQLBackup{Kind: "log", Databases: []repo.SQLDatabase{{Name: "Shop", FirstLSN: "100", LastLSN: "99000000000000500"}}}},
		{SQL: &repo.SQLBackup{Kind: "log", Databases: []repo.SQLDatabase{{Name: "shop", FirstLSN: "99000000000000500", LastLSN: "99000000000000700"}}}},
		{SQL: &repo.SQLBackup{Engine: "mysql", Kind: "log", Databases: []repo.SQLDatabase{{Name: "shop", LastLSN: "mysql-bin.000009"}}}},
	}
	last := StoredLogEnds(sns)
	if got := last["shop"].LastLSN; got != "99000000000000700" {
		t.Fatalf("stored end %q", got)
	}
	if p := logChainGap(last, "SHOP", "99000000000000700"); p != "" {
		t.Errorf("continuous chain reported: %s", p)
	}
	if p := logChainGap(last, "Shop", "99000000000000900"); !strings.Contains(p, "database Shop: the log chain is broken") {
		t.Errorf("gap not reported: %q", p)
	}
	if p := logChainGap(last, "Other", "5"); p != "" {
		t.Errorf("database without stored logs reported: %s", p)
	}
}
