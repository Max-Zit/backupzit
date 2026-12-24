package main

import (
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

func TestSQLLatestRefusesSeveralServers(t *testing.T) {
	latestNote = io.Discard
	defer func() { latestNote = os.Stderr }()
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	n := byte(0)
	snap := func(engine, host, inst, kind string, dbs ...string) *repo.Snapshot {
		n++
		sn := &repo.Snapshot{ID: repo.Hash([]byte{n}), Time: base.Add(time.Duration(n) * time.Hour), Hostname: host, SQL: &repo.SQLBackup{Engine: engine, Instance: inst, Kind: kind}}
		for _, d := range dbs {
			sn.SQL.Databases = append(sn.SQL.Databases, repo.SQLDatabase{Name: d})
		}
		return sn
	}
	sns := []*repo.Snapshot{
		snap("", "a", "", "full", "shop", "one"),           // 0
		snap("", "b", "", "full", "shop"),                  // 1
		snap("", "a", "SQL2", "full", "shop"),              // 2
		snap("", "a", "", "log", "shop", "one"),            // 3
		snap("", "b", "", "log", "one"),                    // 4
		snap("postgres", "a", "5432", "full", "shop"),      // 5
		snap("postgres", "a", "5433", "full", "(cluster)"), // 6
		snap("mysql", "a", "8.0.1", "full", "shop"),        // 7
		snap("mysql", "a", "8.4.0", "full", "shop"),        // 8
		snap("mysql", "b", "8.4.0", "full", "other"),       // 9
	}
	_, err := engineMSSQL.latestFull(sns, "Shop", time.Time{})
	if err == nil {
		t.Fatal("latest chose between three servers")
	}
	for _, want := range []string{"a (default instance): " + sns[0].ID.Short(), "b (default instance): " + sns[1].ID.Short(), "a (SQL2): " + sns[2].ID.Short()} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%v does not name %q", err, want)
		}
	}
	if _, err := enginePG.latestFull(sns, "shop", time.Time{}); err == nil {
		t.Error("latest chose between two PostgreSQL servers")
	}
	for _, c := range []struct {
		e    sqlEngine
		db   string
		stop time.Time
		want *repo.Snapshot
	}{
		{engineMSSQL, "one", time.Time{}, sns[0]},
		{engineMSSQL, "shop", sns[1].Time, sns[0]}, // only one server had it then
		{engineMySQL, "shop", time.Time{}, sns[8]}, // the same server, updated
		{engineMSSQL, "none", time.Time{}, nil},
	} {
		if got, _ := c.e.latestFull(sns, c.db, c.stop); got != c.want {
			t.Errorf("%s before %v: %v, want %v", c.db, c.stop, got, c.want)
		}
	}
	logs, left := engineMSSQL.logsAfter(sns, sns[0], "one")
	if len(logs) != 1 || logs[0] != sns[3] || left != 1 {
		t.Errorf("logs %v, %d left out", logs, left)
	}
}
