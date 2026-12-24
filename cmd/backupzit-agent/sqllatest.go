package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/mssql"
	"github.com/max-zit/backupzit/internal/pgsql"
	"github.com/max-zit/backupzit/internal/repo"
)

// sqlEngine is what the restores of the three database servers need to
// tell their backups apart.
type sqlEngine struct {
	is func(sn *repo.Snapshot) bool
	// source names where a backup comes from. A repository can hold those
	// of several servers.
	source func(sn *repo.Snapshot) string
	// other is an entry that stands for every database ("": none).
	other string
}

func engineIs(name string) func(*repo.Snapshot) bool {
	return func(sn *repo.Snapshot) bool { return sn.SQL != nil && sn.SQL.Engine == name }
}

var (
	engineMSSQL = sqlEngine{is: mssql.IsBackup, source: func(sn *repo.Snapshot) string {
		inst := sn.SQL.Instance
		if inst == "" {
			inst = "default instance"
		}
		return sn.Hostname + " (" + inst + ")"
	}}
	enginePG = sqlEngine{is: engineIs("postgres"), other: pgsql.Cluster, source: func(sn *repo.Snapshot) string {
		return sn.Hostname + " (port " + sn.SQL.Instance + ")"
	}}
	// The instance of a MySQL backup is the server's version.
	engineMySQL = sqlEngine{is: engineIs("mysql"), source: func(sn *repo.Snapshot) string { return sn.Hostname }}
)

func (e sqlEngine) holds(sn *repo.Snapshot, db string) bool {
	return slices.ContainsFunc(sn.SQL.Databases, func(d repo.SQLDatabase) bool {
		return strings.EqualFold(d.Name, db) || e.other != "" && d.Name == e.other
	})
}

// latestFull is the full backup "latest" means: the newest one of database
// db before stop (zero: any). Databases of one name on several hosts or
// instances are different ones, so then it refuses and names the newest
// backup of each: the snapshot ID must be given. sns is sorted by time.
func (e sqlEngine) latestFull(sns []*repo.Snapshot, db string, stop time.Time) (*repo.Snapshot, error) {
	newest := map[string]*repo.Snapshot{}
	var full *repo.Snapshot
	for _, sn := range sns {
		if e.is(sn) && sn.SQL.Kind == "full" && e.holds(sn, db) && (stop.IsZero() || sn.Time.Before(stop)) {
			full = sn
			newest[e.source(sn)] = sn
		}
	}
	if full == nil {
		return nil, fmt.Errorf("no full backup of %s found", db)
	}
	if len(newest) > 1 {
		var from []string
		for src, sn := range newest {
			from = append(from, fmt.Sprintf("%s: %s from %s", src, sn.ID.Short(), sn.Time.Local().Format("2006-01-02 15:04")))
		}
		slices.Sort(from)
		return nil, errors.New("the repository holds full backups of " + db + " from several servers; give the snapshot ID instead of latest (" + strings.Join(from, "; ") + ")")
	}
	fmt.Fprintf(latestNote, "latest: snapshot %s of %s from %s\n", full.ID.Short(), e.source(full), full.Time.Local().Format("2006-01-02 15:04"))
	return full, nil
}

// logsAfter are the log backups after full from the same server; those of
// another one are not part of its chain. left counts the ones left out that
// hold db.
func (e sqlEngine) logsAfter(sns []*repo.Snapshot, full *repo.Snapshot, db string) (logs []*repo.Snapshot, left int) {
	for _, sn := range sns {
		switch {
		case !e.is(sn) || sn.SQL.Kind != "log" || !sn.Time.After(full.Time):
		case !e.is(full) || e.source(sn) == e.source(full):
			logs = append(logs, sn)
		case e.holds(sn, db):
			left++
		}
	}
	return logs, left
}

// restoreLogs is logsAfter that says what it left out.
func (e sqlEngine) restoreLogs(sns []*repo.Snapshot, full *repo.Snapshot, db string) []*repo.Snapshot {
	logs, left := e.logsAfter(sns, full, db)
	if left > 0 {
		fmt.Fprintf(latestNote, "note: %d later log backups of %s are from another server than the full backup (%s) and are not used\n", left, db, e.source(full))
	}
	return logs
}
