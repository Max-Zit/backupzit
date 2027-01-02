package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/mssql"
	"github.com/max-zit/backupzit/internal/mysqldb"
	"github.com/max-zit/backupzit/internal/pgsql"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/runinfo"
)

// sqlBackup backs up SQL Server databases (full, or transaction logs).
func (a *Agent) sqlBackup(ctx context.Context, run api.Run) api.RunResult {
	o := run.SQL
	if o == nil {
		o = &api.SQLRun{}
	}
	r, closeRepo, err := a.openRepo(ctx, run.Repository, true)
	if err != nil {
		return failed(fmt.Errorf("open repository: %w", err))
	}
	defer closeRepo()
	lock, err := r.Lock(ctx, false, lockWait)
	if err != nil {
		return failed(err)
	}
	defer lock.Unlock()
	kind := "full"
	if run.Kind == api.KindSQLLog {
		kind = "log"
	}
	logf := func(msg string, kv ...any) { a.log.Info(msg, append([]any{"run", run.ID}, kv...)...) }
	prog := func(_ string, s *repo.SnapshotStats) { a.progress(ctx, s.BytesRead, 0, s.Files) }
	tags := []string{fmt.Sprintf("run:%d", run.ID), jobTag(run.JobID)}
	var sn *repo.Snapshot
	var problems []string
	switch o.Engine {
	case "postgres":
		port, _ := strconv.Atoi(o.Instance)
		sn, problems, err = pgsql.BackupToRepo(ctx, r, pgsql.BackupOptions{Port: port, Databases: o.Databases, Kind: kind, PITR: o.Logs,
			Version: a.version, Tags: tags, Log: logf, Progress: prog})
	case "mysql":
		mo := mysqldb.BackupOptions{Databases: o.Databases, Kind: kind, PITR: o.Logs, NoData: o.NoData, Version: a.version, Tags: tags, Log: logf, Progress: prog}
		if kind == "log" {
			// Where the stored binary logs of this job end.
			// One that cannot be read only means that some logs are stored
			// once more.
			all, _, lerr := r.ListReadableSnapshots(ctx)
			if lerr != nil {
				return failed(lerr)
			}
			mo.Previous, mo.From = mysqldb.StoredState(jobSnapshots(all, run))
		}
		sn, problems, err = mysqldb.BackupToRepo(ctx, r, mo)
	default:
		mo := mssql.BackupOptions{Instance: o.Instance, Databases: o.Databases, System: o.System,
			Kind: kind, CopyOnly: !o.Logs, Version: a.version, Tags: tags, Log: logf, Progress: prog}
		if kind == "log" {
			// Where the stored log chain of this job ends, to report a gap
			// (a log backup lost after SQL Server truncated the log). The
			// readable snapshots suffice: this only adds a warning.
			if all, _, lerr := r.ListReadableSnapshots(ctx); lerr == nil {
				mo.LastLogs = mssql.StoredLogEnds(jobSnapshots(all, run))
			}
		}
		sn, problems, err = mssql.BackupToRepo(ctx, r, mo)
	}
	if err != nil {
		res := failed(err)
		res.Errors = problems
		return res
	}
	if sn == nil {
		res := api.RunResult{Status: api.StatusSuccess, Message: "No database needed a log backup", Errors: problems}
		if len(problems) > 0 {
			res.Status, res.Message = api.StatusWarning, strings.Join(problems, "; ")
		}
		return res
	}
	stats, _ := json.Marshal(sn.Stats)
	details := runinfo.SQL(sn)
	// The backup holds only the dumps and logs the agent wrote itself: a
	// file it could not read means a database (or a log) is missing.
	if len(sn.Stats.Errors) > 0 {
		res := failed(fmt.Errorf("%s could not be read, the backup is incomplete: %s", count(len(sn.Stats.Errors), "file", "files"), strings.Join(sn.Stats.Errors, "; ")))
		// No restore point: the console must not offer it or chain logs to
		// it, and the snapshot was not saved (archiver CompleteOnly), so
		// the job's retention does not count it (L-N22).
		res.Stats, res.Details = stats, details
		res.Errors = append(problems, sn.Stats.Errors...)
		return res
	}
	res := api.RunResult{Status: api.StatusSuccess, SnapshotID: sn.ID.String(), Stats: stats, Details: details, Errors: problems}
	var size uint64
	dbs := 0
	for _, d := range sn.SQL.Databases {
		size += d.Size
		if !strings.HasPrefix(d.Name, "(") {
			dbs++
		}
	}
	switch {
	case kind == "log" && o.Engine == "mysql":
		res.Message = fmt.Sprintf("Stored binary logs %s to %s (%s)", sn.SQL.Databases[0].FirstLSN, sn.SQL.Databases[0].LastLSN, humanSize(size))
	case kind == "log" && o.Engine == "postgres":
		res.Message = fmt.Sprintf("Archived WAL %s to %s (%s)", sn.SQL.Databases[0].FirstLSN, sn.SQL.Databases[0].LastLSN, humanSize(size))
	case kind == "log":
		res.Message = fmt.Sprintf("Backed up the transaction logs of %s (%s)", count(len(sn.SQL.Databases), "database", "databases"), humanSize(size))
	case o.Engine == "postgres":
		res.Message = fmt.Sprintf("Backed up the PostgreSQL cluster and %s (%s)", count(dbs, "database", "databases"), humanSize(size))
	default:
		res.Message = fmt.Sprintf("Backed up %s (%s)", count(len(sn.SQL.Databases), "database", "databases"), humanSize(size))
	}
	if n := noDataTables(sn.SQL); n > 0 {
		res.Message += fmt.Sprintf("; %s without data (structure and triggers only, as set in the job)", count(n, "table", "tables"))
	}
	if len(problems) > 0 {
		res.Status = api.StatusWarning
		res.Message += ". Problems: " + strings.Join(problems, "; ")
	}
	if kind == "log" {
		return res
	}
	if sqlIncomplete(problems) && run.Retention != nil && !run.Retention.Empty() {
		// A database (or the roles) is missing from this backup: the older
		// backups that hold it stay, as after a VM backup with a missing
		// guest (#38). The locks of immutable storage are still extended,
		// then for every backup of the job.
		run.Retention = nil
		res.Message += ". Older backups were kept: this backup is incomplete, so the job's retention did not run"
	}
	_ = lock.Unlock() // retention needs an exclusive lock
	return a.withRetention(ctx, r, run, res)
}

// sqlIncomplete tells whether the problems of a full SQL backup mean that
// something is missing from it: a database that does not exist, is offline
// or could not be dumped ("database …" in mssql, mysqldb and pgsql), or the
// PostgreSQL roles. Other problems (the binary log is off, WAL archiving
// is not set up) leave a complete backup and do not stop retention.
func sqlIncomplete(problems []string) bool {
	for _, p := range problems {
		if strings.HasPrefix(p, "database ") || strings.HasPrefix(p, "roles were not saved") {
			return true
		}
	}
	return false
}

// noDataTables counts the tables of a MySQL/MariaDB backup dumped without
// their rows (#145).
func noDataTables(b *repo.SQLBackup) int {
	n := 0
	for _, d := range b.Databases {
		n += len(d.DataExcluded)
	}
	return n
}

// sqlRestore restores one database from a full backup and log backups.
func (a *Agent) sqlRestore(ctx context.Context, run api.Run) api.RunResult {
	if run.SQL == nil || run.SQL.Restore == nil {
		return failed(fmt.Errorf("options missing"))
	}
	o := run.SQL.Restore
	r, closeRepo, err := a.openRepo(ctx, run.Repository, false)
	if err != nil {
		return failed(fmt.Errorf("open repository: %w", err))
	}
	defer closeRepo()
	// No prune while the backup is read; what follows (replaying logs, loading
	// the dump) can take hours and needs the repository no more.
	lock, err := r.Lock(ctx, false, lockWait)
	if errors.Is(err, repo.ErrLockNotWritten) {
		a.log.Warn("restore without a repository lock: the storage takes no files", "run", run.ID, "err", err) // as before 0.88
	} else if err != nil {
		return failed(err)
	}
	fetched := func() { _ = lock.Unlock() }
	defer fetched()
	full, err := r.LoadSnapshot(ctx, run.SnapshotID)
	if err != nil {
		return failed(err)
	}
	var logs []*repo.Snapshot
	for _, id := range o.LogSnapshots {
		sn, err := r.LoadSnapshot(ctx, id)
		if err != nil {
			return failed(fmt.Errorf("log backup %s: %w", id, err))
		}
		logs = append(logs, sn)
	}
	logf := func(msg string, kv ...any) { a.log.Info(msg, append([]any{"run", run.ID}, kv...)...) }
	var n int
	note := ""
	if run.SQL.Engine == "postgres" {
		port, _ := strconv.Atoi(run.SQL.Instance)
		pr, err := pgsql.RestoreFromRepo(ctx, r, full, logs, pgsql.RestoreOptions{Port: port, Database: o.Database, Target: o.Target, Replace: o.Replace,
			PointInTime: o.LogSnapshots != nil || !o.StopAt.IsZero(), StopAt: o.StopAt, Log: logf, Fetched: fetched})
		if err != nil {
			return failed(err)
		}
		if o.Database == pgsql.Cluster {
			msg := fmt.Sprintf("The cluster was restored as a separate PostgreSQL instance on port %d, data directory %s", pr.Port, pr.DataDir)
			if !o.StopAt.IsZero() {
				msg += ", as of " + o.StopAt.Local().Format("2006-01-02 15:04:05 MST")
			}
			if pr.Note != "" {
				msg += "; " + pr.Note
			}
			msg += fmt.Sprintf(". Connect with: sudo -u postgres psql -h %s -p %d. Stop it with: sudo -u postgres pg_ctl -D %s stop", pr.Socket, pr.Port, pr.DataDir)
			return api.RunResult{Status: api.StatusSuccess, Message: msg}
		}
		n = pr.WALFiles
		if pr.Note != "" {
			note = "; " + pr.Note
		}
	} else if run.SQL.Engine == "mysql" {
		n, err = mysqldb.RestoreFromRepo(ctx, r, full, logs, mysqldb.RestoreOptions{Database: o.Database, Target: o.Target, Replace: o.Replace,
			PointInTime: o.LogSnapshots != nil || !o.StopAt.IsZero(), StopAt: o.StopAt, Log: logf, Fetched: fetched, Note: func(s string) { note = "; " + s }})
		if err != nil {
			return failed(err)
		}
	} else {
		n, err = mssql.RestoreFromRepo(ctx, r, full, logs, mssql.RepoRestoreOptions{Instance: run.SQL.Instance, Database: o.Database, Target: o.Target,
			Replace: o.Replace, StopAt: o.StopAt, Log: logf, Fetched: fetched})
		if err != nil {
			return failed(err)
		}
	}
	target := o.Target
	if target == "" {
		target = o.Database
	}
	msg := fmt.Sprintf("Database %s restored from the full backup", target)
	if n > 0 {
		msg += " and " + count(n, "log backup", "log backups")
	}
	if !o.StopAt.IsZero() {
		msg += ", to " + o.StopAt.Local().Format("2006-01-02 15:04:05 MST")
	}
	if run.SQL.Engine != "postgres" && target == o.Database {
		msg += "; run a full backup of this database now: log backups from now on do not continue the earlier full backups"
	}
	if run.SQL.Engine == "mysql" {
		if t := mysqldb.DataExcluded(full, o.Database); len(t) > 0 {
			msg += fmt.Sprintf("; %s restored empty (backed up without data, as set in the job): %s", count(len(t), "table", "tables"), strings.Join(t, ", "))
		}
	}
	msg += note
	return api.RunResult{Status: api.StatusSuccess, Message: msg}
}

// jobSnapshots are the snapshots of the run's job among all, never the
// imported backups with the same tag (G3): the stored state of a MySQL
// binary log chain and the end of a SQL Server log chain (X8).
func jobSnapshots(all []*repo.Snapshot, run api.Run) []*repo.Snapshot {
	var mine []*repo.Snapshot
	tag, foreign := jobTag(run.JobID), foreignFilter(run)
	for _, s := range all {
		if hasTag(s, tag) && !foreign(s) {
			mine = append(mine, s)
		}
	}
	return mine
}
