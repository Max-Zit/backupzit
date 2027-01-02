package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/mysqldb"
	"github.com/max-zit/backupzit/internal/pgsql"
	"github.com/max-zit/backupzit/internal/repo"
)

// SQL Server jobs back up databases with SQL Server's own BACKUP statement
// (sql-backup runs, full backups on the job's schedule) and, if set, the
// transaction logs every few minutes (sql-log runs queued by the
// scheduler), so databases can be restored to a point in time.

// sqlDetails are the details of a sql-backup or sql-log run.
func sqlDetails(run Run) *repo.SQLBackup {
	if (run.Kind != api.KindSQLBackup && run.Kind != api.KindSQLLog) || len(run.Details) == 0 {
		return nil
	}
	var d struct {
		SQL *repo.SQLBackup `json:"sql"`
	}
	if json.Unmarshal(run.Details, &d) != nil || d.SQL == nil || len(d.SQL.Databases) == 0 {
		return nil
	}
	return d.SQL
}

// addSQL fills the SQL options of a backup run from its job.
func (s *Server) addSQL(ctx context.Context, run *Run, ar *api.Run) error {
	if run.JobID == nil {
		return errors.New("SQL Server backup without job")
	}
	j, err := s.store.GetJob(ctx, *run.JobID)
	if err != nil {
		return err
	}
	ar.SQL = &api.SQLRun{Engine: j.Options.SQLEngine, Instance: j.Options.SQLInstance, Databases: j.Paths, System: j.Options.SQLSystem, Logs: j.Options.SQLLogMinutes > 0}
	if run.Kind == api.KindSQLBackup && j.Options.SQLEngine == "mysql" && len(j.Excludes) > 0 {
		// An older agent would dump the tables with all their rows.
		if a, err := s.store.GetAgent(ctx, run.AgentID); err == nil && agentOlder(a, minNoDataVersion) {
			return fmt.Errorf("the agent on %s (%s) cannot back up tables without their data yet; update it to %s or newer (Agents page)", a.Hostname, a.Version, minNoDataVersion)
		}
		ar.SQL.NoData = j.Excludes
	}
	return nil
}

// minNoDataVersion is the first agent that backs up MySQL/MariaDB tables
// without their data (#145).
const minNoDataVersion = "0.72.0"

// checkSQLNoData checks the tables a database job backs up without their
// data (#145; kept in the job's excludes, so leaving out more waits for a
// second user like any other exclude): MySQL/MariaDB only, valid
// "database.table" patterns, no binary log backups, an agent that knows
// them.
func checkSQLNoData(agent Agent, j *Job) error {
	if len(j.Excludes) == 0 {
		return nil
	}
	if j.Options.SQLEngine != "mysql" {
		return errors.New("tables without data can be set for MySQL/MariaDB jobs only")
	}
	if len(j.Excludes) > mysqldb.MaxNoData {
		return fmt.Errorf("list at most %d tables without data", mysqldb.MaxNoData)
	}
	for _, p := range j.Excludes {
		if err := mysqldb.CheckNoDataPattern(p); err != nil {
			return fmt.Errorf("tables without data: %w", err)
		}
	}
	if j.Options.SQLLogMinutes > 0 {
		return errors.New("tables without data cannot be combined with log backups: point-in-time restores would replay changes into empty tables; turn the log backups off or remove the tables without data")
	}
	if agentOlder(agent, minNoDataVersion) {
		return fmt.Errorf("the agent on %s (%s) cannot back up tables without their data yet; update it to %s or newer", agent.Hostname, agent.Version, minNoDataVersion)
	}
	return nil
}

// queueDueSQLLogs queues transaction log backups of SQL Server jobs whose
// interval has passed since their last SQL backup, once a full backup
// exists.
func (s *Store) queueDueSQLLogs(ctx context.Context, now time.Time) ([]int64, error) {
	rows, err := s.db.Query(ctx, `SELECT j.id, j.agent_id, j.target_id, (j.options->>'sql_log_minutes')::int FROM jobs j
		WHERE j.enabled AND j.kind='sql' AND coalesce((j.options->>'sql_log_minutes')::int, 0) > 0
		AND EXISTS (SELECT 1 FROM runs b WHERE b.job_id=j.id AND b.kind='sql-backup' AND b.status IN ('success','warning'))
		AND NOT EXISTS (SELECT 1 FROM runs q WHERE q.job_id=j.id AND q.kind IN ('sql-backup','sql-log') AND q.status IN ('queued','running'))`)
	if err != nil {
		return nil, err
	}
	type due struct {
		job, agent, target int64
		minutes            int
	}
	var list []due
	for rows.Next() {
		var d due
		if err := rows.Scan(&d.job, &d.agent, &d.target, &d.minutes); err != nil {
			rows.Close()
			return nil, err
		}
		list = append(list, d)
	}
	rows.Close()
	var queued []int64
	for _, d := range list {
		var last time.Time
		_ = s.db.QueryRow(ctx, `SELECT coalesce(max(coalesce(started_at, queued_at)), 'epoch') FROM runs WHERE job_id=$1 AND kind IN ('sql-backup','sql-log')
			AND coalesce(started_at, queued_at) < now() + interval '10 minutes'`, d.job).Scan(&last)
		if now.Sub(last) < time.Duration(d.minutes)*time.Minute {
			continue
		}
		a, err := s.GetAgent(ctx, d.agent)
		if err != nil {
			continue
		}
		t, err := s.GetTarget(ctx, d.target)
		if err != nil {
			continue
		}
		// Logs are of use only beside the full backup they follow: the
		// repository the job writes to now needs one first.
		var id int64
		err = s.db.QueryRow(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, repo_url, target_id) SELECT $1,$2,'sql-log','schedule',$3::text,$4
			WHERE EXISTS (SELECT 1 FROM runs b WHERE b.job_id=$2 AND b.kind='sql-backup' AND b.status IN ('success','warning')
				AND b.target_id=$4 AND `+sameRepoSQL("b.repo_url", "$3::text")+`) RETURNING id`,
			d.agent, d.job, repoURL(t, a), t.ID).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return queued, err
		}
		queued = append(queued, id)
	}
	return queued, nil
}

// sameRepoSQL tells whether two locations are one repository: of rotating
// USB disks the folder counts, as the label may be a pattern.
func sameRepoSQL(a, b string) string {
	const label = `, '^usb://[^/]*', '')`
	return `(` + a + `=` + b + ` OR (` + a + ` LIKE 'usb://%' AND ` + b + ` LIKE 'usb://%'
		AND regexp_replace(` + a + label + `=regexp_replace(` + b + label + `))`
}

// sqlLogRuns are the successful log backups of a job after a full backup
// run in its repository, oldest first: a job whose computer was connected
// to another agent may have backups in two (0.86). Without the job (deleted, or backups found on storage)
// they are the ones in the same repository of the same job by its tag
// job:N, or by its name when the tag is not known (C10).
func (s *Store) sqlLogRuns(ctx context.Context, full Run) ([]Run, error) {
	usable := ` WHERE r.kind='sql-log' AND r.status IN ('success','warning') AND coalesce(r.snapshot_id,'') <> '' AND NOT r.expired`
	var rows pgx.Rows
	var err error
	if full.JobID != nil {
		rows, err = s.db.Query(ctx, `SELECT `+runCols+runFrom+usable+` AND r.job_id=$1 AND r.id > $2
			AND r.target_id IS NOT DISTINCT FROM $3 AND `+sameRepoSQL("r.repo_url", "$4::text")+` ORDER BY r.id`, *full.JobID, full.ID, full.TargetID, full.RepoURL)
	} else {
		rows, err = s.db.Query(ctx, `SELECT `+runCols+runFrom+` JOIN runs f ON f.id=$1`+usable+`
			AND r.job_id IS NULL AND r.agent_id=f.agent_id AND r.repo_url=f.repo_url AND r.target_id=f.target_id
			AND (r.trigger='imported')=(f.trigger='imported')
			AND CASE WHEN r.job_ref<>0 AND f.job_ref<>0 THEN r.job_ref=f.job_ref ELSE r.job_name<>'' AND r.job_name=f.job_name END
			AND COALESCE(r.details#>>'{sql,engine}','')=COALESCE(f.details#>>'{sql,engine}','') AND COALESCE(r.details#>>'{sql,instance}','')=COALESCE(f.details#>>'{sql,instance}','')
			AND r.queued_at > f.queued_at ORDER BY r.queued_at, r.id`, full.ID)
	}
	if err != nil {
		return nil, err
	}
	// All of them, or a restore to a point in time would end early: of each
	// only what the restore goes by.
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Run, error) {
		r, err := scanRun(row)
		d := sqlDetails(r)
		r.Stats, r.Details, r.Errors, r.Commands = nil, nil, nil, nil
		if d != nil {
			r.Details, _ = json.Marshal(map[string]any{"sql": d})
		}
		return r, err
	})
}

// SQLRestorePoint is what the restore form offers for one database.
type SQLRestorePoint struct {
	Name     string
	Full     time.Time // end of the full backup
	LogUntil time.Time // end of the newest usable log backup (zero: none)
	// NoData: MySQL/MariaDB tables restored without their rows (#145).
	NoData []string
}

// sqlRestorePoints lists the databases of a full backup run and how far
// their log backups reach.
func (s *Store) sqlRestorePoints(ctx context.Context, full Run) []SQLRestorePoint {
	d := sqlDetails(full)
	if d == nil || d.Kind != "full" {
		return nil
	}
	logs, _ := s.sqlLogRuns(ctx, full)
	switch d.Engine {
	case "postgres":
		return pgRestorePoints(d, logs)
	}
	// Each database has log backups of use until a restore replaced it.
	usable := func(db string) []Run {
		at, err := s.sqlRestoredOver(ctx, full, d, db)
		if err != nil {
			return nil // offering less is safe
		}
		return withoutLogsAfter(logs, at)
	}
	if d.Engine == "mysql" {
		return mysqlRestorePoints(d, usable)
	}
	var out []SQLRestorePoint
	for _, db := range d.Databases {
		p := SQLRestorePoint{Name: db.Name, Full: db.Finish}
		last := db.LastLSN
		broken := false
		for _, lr := range usable(db.Name) {
			ld := sqlDetails(lr)
			if ld == nil || broken {
				continue
			}
			for _, x := range ld.Databases {
				if !strings.EqualFold(x.Name, db.Name) || !lsnLess(last, x.LastLSN) {
					continue
				}
				if lsnLess(last, x.FirstLSN) {
					broken = true // gap in the chain: later logs cannot be used
					break
				}
				last, p.LogUntil = x.LastLSN, x.Finish
			}
		}
		out = append(out, p)
	}
	return out
}

func lsnLess(a, b string) bool {
	a, b = strings.TrimLeft(a, "0"), strings.TrimLeft(b, "0")
	if len(a) != len(b) {
		return len(a) < len(b)
	}
	return a < b
}

// QueueSQLRestore restores a database of a full SQL Server backup run.
// o.LogSnapshots non-nil asks for the log backups to be applied (they are
// filled in here); nil restores the full backup only.
func (s *Store) QueueSQLRestore(ctx context.Context, fullRunID, agentID int64, instance string, o api.SQLRestore) (int64, error) {
	// Not on an agent without root (user mode, #161).
	if err := s.refuseUserMode(ctx, agentID, api.KindSQLRestore); err != nil {
		return 0, err
	}
	b, err := s.GetRun(ctx, fullRunID)
	if err != nil {
		return 0, err
	}
	d := sqlDetails(b)
	if d == nil || d.Kind != "full" || b.SnapshotID == "" {
		return 0, errors.New("run has no full SQL Server backup")
	}
	if b.Expired {
		return 0, errExpiredBackup
	}
	var point *SQLRestorePoint
	for _, p := range s.sqlRestorePoints(ctx, b) {
		if strings.EqualFold(p.Name, o.Database) {
			point = &p
		}
	}
	if point == nil {
		return 0, fmt.Errorf("database %s is not in this backup", o.Database)
	}
	o.Target = strings.TrimSpace(o.Target)
	if o.Database == pgsql.Cluster {
		o.Target, o.Replace = "", false
	}
	if len(o.Target) > 128 || strings.ContainsRune(o.Target, 0) {
		return 0, errors.New("invalid database name")
	}
	if strings.EqualFold(o.Target, o.Database) {
		o.Target = ""
	}
	if !o.StopAt.IsZero() {
		if o.StopAt.Before(point.Full) || point.LogUntil.IsZero() || o.StopAt.After(point.LogUntil) {
			return 0, fmt.Errorf("choose a point in time between %s and %s", point.Full.Format("2006-01-02 15:04:05"), point.LogUntil.Format("2006-01-02 15:04:05"))
		}
	}
	a, err := s.GetAgent(ctx, agentID)
	if err != nil {
		return 0, errors.New("unknown agent")
	}
	if err := sqlAgentOK(a, d.Engine); err != nil {
		return 0, err
	}
	if err := (JobOptions{SQLEngine: d.Engine, SQLInstance: instance}).Validate(); err != nil {
		return 0, err
	}
	if d.Engine == "" && (len(instance) > 100 || strings.ContainsAny(instance, " \\/:;\"'")) {
		return 0, errors.New("enter the instance name only, e.g. SQLEXPRESS")
	}
	if o.LogSnapshots != nil {
		o.LogSnapshots = []string{}
		logs, err := s.sqlLogRuns(ctx, b)
		if err != nil {
			return 0, err
		}
		if d.Engine != "postgres" {
			at, err := s.sqlRestoredOver(ctx, b, d, o.Database)
			if err != nil {
				return 0, err
			}
			logs = withoutLogsAfter(logs, at)
		}
		for _, lr := range logs {
			o.LogSnapshots = append(o.LogSnapshots, lr.SnapshotID)
		}
	}
	opts, _ := json.Marshal(api.SQLRun{Engine: d.Engine, Instance: instance, Restore: &o})
	var id int64
	err = s.db.QueryRow(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, repo_url, target_id, snapshot_id, vm_restore)
		VALUES($1,$2,'sql-restore','manual',$3,$4,$5,$6) RETURNING id`, agentID, b.JobID, b.RepoURL, b.TargetID, b.SnapshotID, opts).Scan(&id)
	return id, err
}

func sqlRestoreOptions(run Run) *api.SQLRun {
	if run.Kind != api.KindSQLRestore || len(run.VMRestore) == 0 {
		return nil
	}
	var o api.SQLRun
	if json.Unmarshal(run.VMRestore, &o) != nil {
		return nil
	}
	return &o
}

// jobSQLInstance is the instance of the SQL Server job of a run.
func (s *Store) jobSQLInstance(ctx context.Context, run Run) string {
	if run.JobID == nil {
		return ""
	}
	j, err := s.GetJob(ctx, *run.JobID)
	if err != nil {
		return ""
	}
	return j.Options.SQLInstance
}

// sqlAgentOK checks that an agent can run jobs and restores of a database
// engine: SQL Server on Windows, PostgreSQL and MySQL on Linux.
func sqlAgentOK(a Agent, engine string) error {
	windows := windowsOS(a.OS)
	switch {
	case a.Recovery:
		return fmt.Errorf("%s is a recovery environment", a.Hostname)
	case engine == "" && !windows:
		return fmt.Errorf("%s is not a Windows machine; SQL Server jobs run on the Windows machine with SQL Server", a.Hostname)
	case engine != "" && windows:
		return fmt.Errorf("%s is a Windows machine; %s jobs run on the Linux database server", a.Hostname, engineTitle(engine))
	}
	return nil
}

func engineTitle(e string) string {
	return map[string]string{"": "SQL Server", "postgres": "PostgreSQL", "mysql": "MySQL/MariaDB"}[e]
}

// sqlRestoreAgents are the agents a database of this backup can be
// restored on.
func sqlRestoreAgents(agents []Agent, d *repo.SQLBackup) []Agent {
	if d == nil {
		return nil
	}
	var out []Agent
	for _, a := range agents {
		if sqlAgentOK(a, d.Engine) == nil {
			out = append(out, a)
		}
	}
	return out
}

// pgRestorePoints: every database (from its pg_dump) and the whole
// cluster; WAL covers all of them alike, as far as it is complete.
func pgRestorePoints(d *repo.SQLBackup, logs []Run) []SQLRestorePoint {
	var cl *repo.SQLDatabase
	for i := range d.Databases {
		if d.Databases[i].Name == pgsql.Cluster {
			cl = &d.Databases[i]
		}
	}
	if cl == nil {
		return nil
	}
	var until time.Time
	last := cl.LastLSN
	for _, lr := range logs {
		ld := sqlDetails(lr)
		if ld == nil || ld.Engine != "postgres" {
			continue
		}
		for _, w := range ld.Databases {
			if w.Name != pgsql.WAL || w.LastLSN < cl.FirstLSN {
				continue
			}
			if pgsql.MissingSegment(last, &w) != "" {
				return pgPoints(d, cl, until)
			}
			// The WAL was closed when the log backup began: what was
			// committed while it was copied is in the next one.
			until, last = closedAt(w), w.LastLSN
		}
	}
	return pgPoints(d, cl, until)
}

func pgPoints(d *repo.SQLBackup, cl *repo.SQLDatabase, until time.Time) []SQLRestorePoint {
	var out []SQLRestorePoint
	for _, db := range d.Databases {
		if strings.HasPrefix(db.Name, "(") {
			continue
		}
		out = append(out, SQLRestorePoint{Name: db.Name, Full: cl.Finish, LogUntil: until})
	}
	return append(out, SQLRestorePoint{Name: pgsql.Cluster, Full: cl.Finish, LogUntil: until})
}

// mysqlRestorePoints: each database from its dump, then the binary logs
// from the dump's position on, as far as they are complete.
func mysqlRestorePoints(d *repo.SQLBackup, usable func(db string) []Run) []SQLRestorePoint {
	var out []SQLRestorePoint
	for _, db := range d.Databases {
		if strings.HasPrefix(db.Name, "(") {
			continue
		}
		p := SQLRestorePoint{Name: db.Name, Full: db.Finish, NoData: db.DataExcluded}
		// No binary logs are replayed into tables dumped without data.
		if f, _, ok := strings.Cut(db.FirstLSN, ":"); ok && len(db.DataExcluded) == 0 {
			want := f
		chain:
			for _, lr := range usable(db.Name) {
				ld := sqlDetails(lr)
				if ld == nil || ld.Engine != "mysql" {
					continue
				}
				for _, b := range ld.Databases {
					if b.Name != mysqldb.Binlog {
						continue
					}
					use, end := mysqldb.ChainStep(db.Start, want, !p.LogUntil.IsZero(), &b)
					if end {
						break chain
					}
					if !use {
						continue
					}
					if mysqldb.BinlogLess(want, b.FirstLSN) {
						break chain
					}
					p.LogUntil, want = closedAt(b), mysqldb.NextBinlog(b.LastLSN) // the logs were closed then
				}
			}
		}
		out = append(out, p)
	}
	return out
}

// dbName limits the name of a database restored under a new name; the
// agents quote it as well. No leading "-": the database tools would read
// such a name as an option (e.g. --file=...).
var dbName = regexp.MustCompile(`^[\p{L}\p{N}_$ .][\p{L}\p{N}_$ .-]{0,127}$`)

// sqlRestoredOver is when the database db of the full backup was last replaced
// by a restore from it or another backup (zero: never since). Log backups made
// after that do not follow the full backup: replayed, they would miss the
// changes the restore left out, or be refused once the database is gone. In
// PostgreSQL the restore is in the WAL itself.
func (s *Store) sqlRestoredOver(ctx context.Context, full Run, d *repo.SQLBackup, db string) (time.Time, error) {
	var at *time.Time
	err := s.db.QueryRow(ctx, `SELECT min(COALESCE(started_at, queued_at)) FROM runs WHERE agent_id=$1 AND kind='sql-restore' AND status<>'queued' AND started_at IS NOT NULL
		AND COALESCE(vm_restore->>'engine','')=$2 AND lower(COALESCE(vm_restore->>'instance',''))=lower($3) AND COALESCE(started_at, queued_at) > $4
		AND lower(COALESCE(NULLIF(vm_restore#>>'{restore,target}',''), vm_restore#>>'{restore,database}'))=lower($5)`,
		full.AgentID, d.Engine, d.Instance, full.QueuedAt, db).Scan(&at)
	if err != nil || at == nil {
		return time.Time{}, err
	}
	return *at, nil
}

var errConsoleDatabase = errors.New("PostgreSQL on the computer of the console holds its users, tokens and settings: only an administrator restores its databases")

// closedAt is until when a PostgreSQL or MySQL log backup holds all changes.
func closedAt(d repo.SQLDatabase) time.Time {
	if d.Start.IsZero() {
		return d.Finish
	}
	return d.Start
}

// withoutLogsAfter leaves out the log backups that began after at.
func withoutLogsAfter(logs []Run, at time.Time) []Run {
	if at.IsZero() {
		return logs
	}
	return slices.DeleteFunc(slices.Clone(logs), func(r Run) bool { return r.StartedAt != nil && r.StartedAt.After(at) })
}

// handleSQLRestore handles the SQL Server restore form.
func (s *Server) handleSQLRestore(w http.ResponseWriter, r *http.Request, runID int64, back string) {
	o := api.SQLRestore{Database: r.FormValue("database"), Target: r.FormValue("target")}
	o.Replace = r.FormValue("replace") == "on"
	if r.FormValue("target_mode") == "original" || o.Database == pgsql.Cluster {
		o.Target = ""
	} else if strings.TrimSpace(o.Target) == "" {
		redirectErr(w, r, back, errors.New("enter the name of the new database"))
		return
	} else if strings.TrimSpace(o.Target) != o.Target {
		// Never restored under a name that differs from the shown one only
		// by spaces nobody sees (#145).
		redirectErr(w, r, back, errors.New("the name of the new database must not start or end with a space"))
		return
	} else if strings.EqualFold(o.Target, o.Database) {
		// "As a new database" with the original's own name would restore
		// over the original (#145).
		redirectErr(w, r, back, errors.New("the new name is the name of the original database: choose a different name, or restore it under its original name"))
		return
	} else if !dbName.MatchString(o.Target) {
		redirectErr(w, r, back, errors.New("a database name may contain letters, digits, spaces and _ - $ . only"))
		return
	}
	switch r.FormValue("point") {
	case "latest":
		o.LogSnapshots = []string{}
	case "time":
		v := r.FormValue("stop_at")
		t, err := time.ParseInLocation("2006-01-02T15:04:05", v, time.Local)
		if err != nil {
			if t, err = time.ParseInLocation("2006-01-02T15:04", v, time.Local); err != nil {
				redirectErr(w, r, back, errors.New("enter the point in time"))
				return
			}
		}
		o.StopAt, o.LogSnapshots = t, []string{}
	}
	// Its own PostgreSQL holds the users, tokens and settings of the console:
	// for administrators, like the files of it.
	if !mayGetConsoleConfig(r) {
		if b, err := s.store.GetRun(r.Context(), runID); err != nil {
			redirectErr(w, r, back, err)
			return
		} else if d := sqlDetails(b); d != nil && d.Engine == "postgres" && s.runOnConsoleHost(r.Context(), b, "") {
			redirectErr(w, r, back, errConsoleDatabase)
			return
		}
	}
	rid, err := s.store.QueueSQLRestore(r.Context(), runID, formID(r, "agent_id"), strings.TrimSpace(r.FormValue("instance")), o)
	if err != nil {
		redirectErr(w, r, back, err)
		return
	}
	s.audit(r, "restore.sql", "run #%d: database %s from backup #%d as %q (replace %v, point %s)", rid, o.Database, runID, o.Target, o.Replace, r.FormValue("point"))
	redirectMsg(w, r, fmt.Sprintf("/runs/%d", rid), "Database restore queued.")
}
