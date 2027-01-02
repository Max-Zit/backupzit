// Package mysqldb backs up and restores MySQL and MariaDB databases with
// their own tools: a mysqldump of each database that records the binary log
// position, and the binary logs for point-in-time recovery. The agent runs
// as root and signs in over the local socket (unix_socket/auth_socket for
// root, or /root/.my.cnf).
package mysqldb

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/archiver"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/restorer"
	"github.com/max-zit/backupzit/internal/stagedir"
)

// Binlog is the entry name of stored binary logs in a backup.
const Binlog = "(binlog)"

// WorkDir holds the dumps and binary logs of a backup and the files of a
// restore while they are used: the agent's own folder (S19). Before 0.71
// it was /var/lib/backupzit, the console's folder when the console runs on
// the same machine, whose service user could have read the dumps or
// swapped them before a restore.
var WorkDir = "/var/lib/backupzit-agent"

// System databases, never dumped.
var systemDBs = map[string]bool{"information_schema": true, "performance_schema": true, "sys": true, "mysql": true}

// Server is the local MySQL or MariaDB server.
type Server struct {
	Version string
	MariaDB bool
	LogBin  bool
	BinBase string // log_bin_basename
	// BinlogFormat is @@binlog_format (ROW, MIXED, STATEMENT; "" when unknown).
	BinlogFormat string
	// GTIDMode is @@GLOBAL.gtid_mode of MySQL (OFF, OFF_PERMISSIVE,
	// ON_PERMISSIVE, ON; "" for MariaDB or when unknown).
	GTIDMode string
	tool     map[string]string
	// noGTIDOption: the dump tool does not know --set-gtid-purged (the
	// MariaDB tool against a MySQL server).
	noGTIDOption bool
}

func pick(names ...string) string {
	for _, n := range names {
		if p, err := exec.LookPath(n); err == nil {
			return p
		}
	}
	return names[len(names)-1]
}

func run(ctx context.Context, stdin io.Reader, stdout io.Writer, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...) // #nosec G204 -- fixed program; arguments are separate values, no shell
	cmd.Dir = "/"
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	var errb bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = err.Error()
		}
		if l := strings.Split(msg, "\n"); len(l) > 4 {
			msg = strings.Join(l[len(l)-4:], " ")
		}
		return fmt.Errorf("%s: %s", filepath.Base(name), msg)
	}
	return nil
}

// Open connects to the local server.
func Open(ctx context.Context) (*Server, error) {
	s := &Server{tool: map[string]string{
		"client": pick("mariadb", "mysql"),
		"dump":   pick("mariadb-dump", "mysqldump"),
		"binlog": pick("mariadb-binlog", "mysqlbinlog"),
	}}
	out, err := s.queryRaw(ctx, "SELECT @@version, @@log_bin, coalesce(@@log_bin_basename, '')")
	if err != nil {
		if strings.Contains(err.Error(), "executable file not found") {
			return nil, errors.New("the MySQL/MariaDB client tools are needed on this machine")
		}
		return nil, fmt.Errorf("cannot connect to MySQL/MariaDB as root over the local socket: %w", err)
	}
	if s.Version, s.LogBin, s.BinBase, err = parseProbe(out); err != nil {
		return nil, err
	}
	s.MariaDB = strings.Contains(strings.ToLower(s.Version), "mariadb")
	// Separately and without failing: a server without the variable still
	// backs up.
	if f, err := s.Query(ctx, "SELECT @@binlog_format"); err == nil {
		s.BinlogFormat = strings.ToUpper(strings.TrimSpace(f))
	}
	// MySQL only: MariaDB has GTIDs of its own and no such variable, and
	// its dumps and replays stay as they are.
	if !s.MariaDB {
		if g, err := s.Query(ctx, "SELECT @@GLOBAL.gtid_mode"); err == nil {
			s.GTIDMode = strings.ToUpper(strings.TrimSpace(g))
		}
	}
	return s, nil
}

// gtidOn tells whether the server is MySQL with GTIDs (any gtid_mode but
// OFF, as mysqldump decides it). Its dumps then leave out
// SET @@GLOBAL.GTID_PURGED, which fails to load into a server that has
// already executed those transactions (the original server always has),
// and replays drop the GTIDs of the binary logs, which the server would
// otherwise skip as already executed without any error.
func (s *Server) gtidOn() bool {
	return !s.MariaDB && s.GTIDMode != "" && s.GTIDMode != "OFF"
}

// Query runs SQL and returns the rows (tab-separated columns).
func (s *Server) Query(ctx context.Context, sql string) (string, error) {
	var out bytes.Buffer
	err := run(ctx, nil, &out, s.tool["client"], "--local-infile=0", "-N", "-B", "-e", sql)
	return strings.TrimSpace(out.String()), err
}

// queryRaw is Query without trimming: an empty last column (a tab at the
// end of the row) stays.
func (s *Server) queryRaw(ctx context.Context, sql string) (string, error) {
	var out bytes.Buffer
	err := run(ctx, nil, &out, s.tool["client"], "--local-infile=0", "-N", "-B", "-e", sql)
	return out.String(), err
}

// parseProbe reads the answer to the probe of Open (version, log_bin and
// log_bin_basename): one row of three tab-separated columns, the last one
// empty when the binary log is off (#119).
func parseProbe(out string) (version string, logBin bool, binBase string, err error) {
	line, _, _ := strings.Cut(strings.TrimLeft(out, "\r\n"), "\n")
	f := strings.Split(strings.TrimRight(line, "\r"), "\t")
	if len(f) != 3 || strings.TrimSpace(f[0]) == "" {
		return "", false, "", fmt.Errorf("unexpected answer %q", strings.TrimSpace(out))
	}
	return strings.TrimSpace(f[0]), strings.TrimSpace(f[1]) == "1", strings.TrimSpace(f[2]), nil
}

// Databases lists the user databases.
func (s *Server) Databases(ctx context.Context) ([]string, error) {
	out, err := s.Query(ctx, "SHOW DATABASES")
	if err != nil {
		return nil, err
	}
	return parseDatabases(out), nil
}

// parseDatabases reads the answer to SHOW DATABASES: one name per line,
// with the escapes of the batch output undone (a name with a backslash,
// tab or newline comes escaped, and mysqldump needs the real name).
func parseDatabases(out string) []string {
	var dbs []string
	for _, d := range strings.Split(out, "\n") {
		d = unescapeBatch(strings.TrimSuffix(d, "\r"))
		if d != "" && !systemDBs[strings.ToLower(d)] {
			dbs = append(dbs, d)
		}
	}
	return dbs
}

// dumpFile returns a file name in stage for the dump of db that no other
// database of this run uses: safeName maps several characters to "_".
func dumpFile(stage, db string, used map[string]bool) string {
	base := safeName(db)
	name := base + ".sql"
	for i := 2; used[name]; i++ {
		name = fmt.Sprintf("%s-%d.sql", base, i)
	}
	used[name] = true
	return filepath.Join(stage, name)
}

var posRe = regexp.MustCompile(`(?:MASTER_LOG_FILE|SOURCE_LOG_FILE)='([^']+)',\s*(?:MASTER_LOG_POS|SOURCE_LOG_POS)=(\d+)`)

// dump writes a mysqldump of db (without CREATE DATABASE, so it can be
// loaded under any name) and returns the binary log position it matches.
// The tables in noData come first, without their rows (#145).
func (s *Server) dump(ctx context.Context, db, file string, noData []string) (string, error) {
	var off int64
	if len(noData) > 0 {
		if err := s.dumpAt(ctx, file, 0, schemaDumpArgs(db, noData)); err != nil {
			return "", err
		}
		fi, err := os.Stat(file)
		if err != nil {
			return "", err
		}
		off = fi.Size()
	}
	err := s.dumpAt(ctx, file, off, dataDumpArgs(db, noData, s.LogBin, s.MariaDB, false))
	if err != nil && s.LogBin && !s.MariaDB && strings.Contains(err.Error(), "source-data") {
		// MySQL before 8.0.26.
		err = s.dumpAt(ctx, file, off, dataDumpArgs(db, noData, s.LogBin, s.MariaDB, true))
	}
	if err != nil || !s.LogBin {
		return "", err
	}
	h, err := os.Open(file) // #nosec G304 -- database files and dumps in the agent's working folder
	if err != nil {
		return "", err
	}
	defer h.Close()
	if _, err := h.Seek(off, io.SeekStart); err != nil {
		return "", err
	}
	sc := bufio.NewScanner(h)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for i := 0; i < 200 && sc.Scan(); i++ {
		if m := posRe.FindStringSubmatch(sc.Text()); m != nil {
			return m[1] + ":" + m[2], nil
		}
	}
	return "", nil
}

// dumpAt runs mysqldump with args into file from offset off on (what was
// there from off on is replaced).
func (s *Server) dumpAt(ctx context.Context, file string, off int64, args []string) error {
	if !s.gtidOn() || s.noGTIDOption {
		return s.dumpTo(ctx, file, off, args)
	}
	err := s.dumpTo(ctx, file, off, withGTIDPurgedOff(args))
	if err != nil && strings.Contains(err.Error(), "set-gtid-purged") {
		// The MariaDB dump tool against a MySQL server: it writes no
		// MySQL GTIDs anyway.
		s.noGTIDOption = true
		err = s.dumpTo(ctx, file, off, args)
	}
	return err
}

// withGTIDPurgedOff adds --set-gtid-purged=OFF to mysqldump arguments,
// before the "--" that ends the options.
func withGTIDPurgedOff(args []string) []string {
	out := make([]string, 0, len(args)+1)
	for i, a := range args {
		if a == "--" {
			out = append(out, "--set-gtid-purged=OFF")
			return append(out, args[i:]...)
		}
		out = append(out, a)
	}
	return append(out, "--set-gtid-purged=OFF")
}

// dumpTo is dumpAt with the arguments as they are.
func (s *Server) dumpTo(ctx context.Context, file string, off int64, args []string) error {
	f, err := os.OpenFile(file, os.O_CREATE|os.O_WRONLY, 0o600) // #nosec G304 -- database files and dumps in the agent's working folder
	if err != nil {
		return err
	}
	if err = f.Truncate(off); err == nil {
		_, err = f.Seek(off, io.SeekStart)
	}
	if err == nil {
		err = run(ctx, nil, f, s.tool["dump"], args...)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// BackupOptions select what BackupToRepo does.
type BackupOptions struct {
	Databases []string // empty: all user databases
	Kind      string   // "full" or "log" (binary logs)
	PITR      bool
	// NoData are "database.table" patterns of tables dumped without their
	// rows (full backups; not with PITR).
	NoData   []string
	Previous string // newest binary log already stored ("" = none)
	From     string // with no Previous: the oldest binary log needed
	Tags     []string
	Version  string
	Log      func(msg string, args ...any)
	Progress func(path string, s *repo.SnapshotStats)
}

// The problems of a full backup that are about the server's settings for
// point-in-time recovery only: the dumps are complete.
const (
	hintBinlogOff    = "point-in-time recovery is not possible: the binary log is off"
	hintBinlogFormat = "the binary log format is "
)

// IsHint tells whether a problem BackupToRepo returned is one of those.
func IsHint(problem string) bool {
	return strings.HasPrefix(problem, hintBinlogOff) || strings.HasPrefix(problem, hintBinlogFormat)
}

var stageName = stagedir.Name("mysqlstage-", "mysql-restore-")

// newStage creates the working folder of a run in WorkDir, after removing
// those interrupted runs left; done removes it.
func newStage(prefix string, log func(string, ...any)) (dir string, done func(), err error) {
	for _, p := range stagedir.Clean(WorkDir, stageName) {
		if log != nil {
			log("removed the working folder an interrupted run left", "folder", p)
		}
	}
	dir = filepath.Join(WorkDir, fmt.Sprintf("%s%d", prefix, time.Now().UnixNano()))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", nil, err
	}
	if done, err = stagedir.Hold(dir); err != nil {
		_ = os.RemoveAll(dir)
		return "", nil, fmt.Errorf("lock the working folder: %w", err)
	}
	return dir, done, nil
}

// BackupToRepo stores dumps of the databases (full) or the binary logs
// closed since Previous (log) in a snapshot of r. A snapshot that misses a
// file it could not read comes back unsaved (Stats.Errors, zero ID).
func BackupToRepo(ctx context.Context, r *repo.Repository, o BackupOptions) (*repo.Snapshot, []string, error) {
	if o.Log == nil {
		o.Log = func(string, ...any) {}
	}
	s, err := Open(ctx)
	if err != nil {
		return nil, nil, err
	}
	stage, done, err := newStage("mysqlstage-", o.Log)
	if err != nil {
		return nil, nil, err
	}
	defer done()
	meta := &repo.SQLBackup{Engine: "mysql", Instance: s.Version, Kind: o.Kind}
	var problems []string
	if o.Kind == "log" {
		if !o.PITR {
			return nil, nil, nil
		}
		if !s.LogBin {
			return nil, []string{"the binary log is off: add log_bin and server_id to the server configuration and restart it (see BackupZit documentation)"}, nil
		}
		start := time.Now()
		if _, err := s.Query(ctx, "FLUSH BINARY LOGS"); err != nil {
			return nil, nil, err
		}
		out, err := s.Query(ctx, "SHOW BINARY LOGS")
		if err != nil {
			return nil, nil, err
		}
		var files []string
		for _, l := range strings.Split(out, "\n") {
			n := strings.SplitN(l, "\t", 2)[0]
			if n == "" {
				continue
			}
			if !validBinlogName(n, s.BinBase) {
				return nil, nil, fmt.Errorf("the server names a binary log %q that does not belong to %s; nothing was stored", n, s.BinBase)
			}
			files = append(files, n)
		}
		sort.Slice(files, func(i, j int) bool { return binlogLess(files[i], files[j]) })
		if len(files) > 0 {
			if o.Previous != "" && numberedAnew(o.Previous, files[len(files)-1]) {
				problems = append(problems, fmt.Sprintf("the server numbers its binary logs anew (after %s it writes %s now: RESET MASTER, or a new server): point-in-time restores of the backups made so far end at %s, and later points need a new full backup; run one now", o.Previous, files[len(files)-1], o.Previous))
				o.Previous, o.From = "", ""
			}
			files = files[:len(files)-1] // the newest one is still being written
		}
		dir := filepath.Join(stage, "binlog")
		_ = os.MkdirAll(dir, 0o700)
		var stored []string
		var size uint64
		for _, f := range files {
			if (o.Previous != "" && !binlogLess(o.Previous, f)) || (o.Previous == "" && o.From != "" && binlogLess(f, o.From)) {
				continue
			}
			src := filepath.Join(filepath.Dir(s.BinBase), f)
			if err := copyFile(src, filepath.Join(dir, f)); err != nil {
				return nil, nil, err
			}
			fi, _ := os.Stat(src)
			if fi != nil {
				size += uint64(fi.Size()) // #nosec G115 -- file sizes and counts are not negative
			}
			stored = append(stored, f)
		}
		if len(stored) == 0 {
			return nil, problems, nil
		}
		if o.Previous != "" && nextBinlog(o.Previous) != stored[0] {
			problems = append(problems, fmt.Sprintf("binary logs between %s and %s are missing (removed by the server before they were stored); point-in-time restores cannot cross this gap", o.Previous, stored[0]))
		}
		meta.Databases = []repo.SQLDatabase{{Name: Binlog, File: dir, FirstLSN: stored[0], LastLSN: stored[len(stored)-1], Size: size, Start: start, Finish: time.Now()}}
	} else {
		meta.Kind = "full"
		if o.PITR && len(o.NoData) > 0 {
			return nil, nil, errNoDataWithLogs
		}
		for _, p := range o.NoData {
			if err := CheckNoDataPattern(p); err != nil {
				return nil, nil, err
			}
		}
		used := make([]bool, len(o.NoData))
		if o.PITR && !s.LogBin {
			problems = append(problems, hintBinlogOff+" (add log_bin and server_id to the server configuration and restart it)")
		} else if o.PITR && s.BinlogFormat != "" && s.BinlogFormat != "ROW" {
			// A20: a warning only; the backup is complete.
			problems = append(problems, hintBinlogFormat+s.BinlogFormat+": point-in-time restores replay statements, which can give a different result than on the original server; set binlog_format=ROW")
		}
		dbs, err := s.Databases(ctx)
		if err != nil {
			return nil, nil, err
		}
		for _, want := range o.Databases {
			if !containsFold(dbs, want) {
				problems = append(problems, fmt.Sprintf("database %s does not exist", want))
			}
		}
		files := map[string]bool{}
		for _, db := range dbs {
			if len(o.Databases) > 0 && !containsFold(o.Databases, db) {
				continue
			}
			f := dumpFile(stage, db, files)
			t0 := time.Now()
			var noData []string
			if mentionsDB(o.NoData, db) {
				tables, err := s.baseTables(ctx, db)
				if err != nil {
					problems = append(problems, fmt.Sprintf("database %s: list its tables: %v", db, err))
					continue
				}
				noData = noDataFor(o.NoData, db, tables, used)
			}
			o.Log("mysqldump", "database", db, "tables_without_data", len(noData))
			pos, err := s.dump(ctx, db, f, noData)
			if err != nil {
				problems = append(problems, fmt.Sprintf("database %s: %v", db, err))
				continue
			}
			fi, _ := os.Stat(f)
			var size uint64
			if fi != nil {
				size = uint64(fi.Size()) // #nosec G115 -- file sizes and counts are not negative
			}
			meta.Databases = append(meta.Databases, repo.SQLDatabase{Name: db, File: f, Size: size, FirstLSN: pos, LastLSN: pos, Start: t0, Finish: time.Now(), DataExcluded: noData})
		}
		for i, p := range o.NoData {
			if !used[i] {
				// A typo would back up nothing less, but say so.
				problems = append(problems, fmt.Sprintf("tables without data: %s matches no table (no data was left out for it)", p))
			}
		}
		if len(meta.Databases) == 0 {
			return nil, problems, errors.New("no database was backed up")
		}
	}
	sn, err := archiver.Run(ctx, r, archiver.Options{Paths: []string{stage}, Excludes: []string{stagedir.LockName}, NoParent: true, Version: o.Version, Tags: o.Tags, SQL: meta, Progress: o.Progress, CompleteOnly: true})
	return sn, problems, err
}

// nextBinlog returns the binary log after name ("mysql-bin.000007" ->
// "mysql-bin.000008").
func nextBinlog(name string) string {
	i := strings.LastIndex(name, ".")
	if i < 0 {
		return ""
	}
	n, err := strconv.Atoi(name[i+1:])
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%s.%0*d", name[:i], len(name)-i-1, n+1)
}

// NextBinlog is nextBinlog for the console.
func NextBinlog(name string) string { return nextBinlog(name) }

// RestoreOptions select what RestoreFromRepo restores.
type RestoreOptions struct {
	Database string
	Target   string // "" = original name
	Replace  bool
	// PointInTime replays the binary logs after the dump up to StopAt
	// (zero: as far as they reach).
	PointInTime bool
	StopAt      time.Time
	Log         func(msg string, args ...any)
	// Note (optional) gets what the user should know about the result.
	Note func(text string)
	// Fetched, if set, is called once everything was read from the repository.
	Fetched func()
}

// RestoreFromRepo loads a database dump into the server (under Target) and
// replays the stored binary logs for it.
func RestoreFromRepo(ctx context.Context, r *repo.Repository, full *repo.Snapshot, logs []*repo.Snapshot, o RestoreOptions) (int, error) {
	if o.Log == nil {
		o.Log = func(string, ...any) {}
	}
	d := find(full, o.Database)
	if full.SQL == nil || full.SQL.Engine != "mysql" || full.SQL.Kind != "full" || d == nil {
		return 0, fmt.Errorf("database %s is not in this backup", o.Database)
	}
	target := o.Target
	if target == "" {
		target = o.Database
	}
	s, err := Open(ctx)
	if err != nil {
		return 0, err
	}
	work, done, err := newStage("mysql-restore-", o.Log)
	if err != nil {
		return 0, err
	}
	defer done()
	fetch := func(sn *repo.Snapshot, path, sub string) (string, error) {
		t := filepath.Join(work, sub)
		// Private: files and folders of root's own; a link in the backup is an
		// error, before the database that is to be replaced is dropped.
		st, err := restorer.Run(ctx, r, sn, restorer.Options{Target: t, Include: []string{path}, Private: true})
		if err != nil {
			return "", err
		}
		// An unreadable binary log would replay across a gap.
		if len(st.Errors) > 0 {
			return "", fmt.Errorf("could not read the backup completely: %s", strings.Join(st.Errors, "; "))
		}
		return filepath.Join(t, strings.TrimPrefix(path, "/")), nil
	}
	// Binary logs to replay, checked before anything is changed.
	var binlogs []string
	startFile, startPos := "", ""
	if o.PointInTime {
		if d.FirstLSN == "" {
			return 0, errors.New("this dump has no binary log position (the binary log was off); only the dump can be restored")
		}
		if len(d.DataExcluded) > 0 {
			return 0, errors.New("this dump holds some tables without their data; binary logs cannot be replayed into them, only the dump can be restored")
		}
		startFile, startPos, _ = strings.Cut(d.FirstLSN, ":")
		want := startFile
		if !o.StopAt.IsZero() && o.StopAt.Before(d.Start) {
			return 0, fmt.Errorf("the backup was made at %s, after the time asked for; use an earlier full backup", d.Start.Local().Format("2006-01-02 15:04:05"))
		}
		var reach time.Time
		for i, sn := range logs {
			b := find(sn, Binlog)
			if b == nil || sn.SQL.Engine != "mysql" {
				continue
			}
			use, end := ChainStep(d.Start, want, len(binlogs) > 0, b)
			if end {
				if !o.StopAt.IsZero() {
					return 0, fmt.Errorf("the binary logs from %s on are of a new numbering of the server (RESET MASTER, or a new server) and do not follow this backup; restore to an earlier point, or from a later full backup", b.Start.Local().Format("2006-01-02 15:04"))
				}
				break
			}
			if !use {
				continue
			}
			if binlogLess(want, b.FirstLSN) {
				return 0, fmt.Errorf("binary log %s is missing; restore to a point before %s", want, b.Start.Format("2006-01-02 15:04"))
			}
			dir, err := fetch(sn, b.File, fmt.Sprintf("b%d", i))
			if err != nil {
				return 0, err
			}
			entries, _ := os.ReadDir(dir)
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			for _, n := range binlogsFrom(names, want) {
				p := filepath.Join(dir, n)
				if err := regularFile(p); err != nil {
					return 0, err
				}
				binlogs = append(binlogs, p)
			}
			want = nextBinlog(b.LastLSN)
			reach = b.Start // the logs were closed then: later changes are in the next one
			if !o.StopAt.IsZero() && !reach.Before(o.StopAt) {
				break
			}
		}
		if len(binlogs) > 0 && o.StopAt.After(reach) {
			return 0, fmt.Errorf("the log backups reach until %s only; restore to that time or an earlier one, or after the next log backup", reach.Local().Format("2006-01-02 15:04:05"))
		}
		sort.Slice(binlogs, func(i, j int) bool { return binlogLess(filepath.Base(binlogs[i]), filepath.Base(binlogs[j])) })
		if len(binlogs) == 0 || filepath.Base(binlogs[0]) != startFile {
			return 0, fmt.Errorf("binary log %s (the position of the dump) is not stored yet; wait for the next log backup or restore the dump only", startFile)
		}
	}
	o.Log("reading the dump", "database", o.Database)
	dump, err := fetch(full, d.File, "dump")
	if err != nil {
		return 0, err
	}
	if o.Fetched != nil {
		o.Fetched()
	}
	if err := regularFile(dump); err != nil {
		return 0, err
	}
	f, err := os.OpenFile(dump, os.O_RDONLY|oNoFollow, 0) // #nosec G304 -- the dump in the agent's working folder
	if err != nil {
		return 0, err
	}
	defer f.Close()
	// Before anything is changed: a server that refuses the account must not
	// lose the database that is to be replaced.
	var user *replayUser
	if len(binlogs) > 0 {
		if user, err = s.newReplayUser(ctx, target, work); err != nil {
			return 0, err
		}
		defer user.drop(ctx)
	}
	q := "`" + strings.ReplaceAll(target, "`", "``") + "`"
	exists, err := s.Query(ctx, "SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name = '"+strings.NewReplacer(`\`, `\\`, "'", "''").Replace(target)+"'")
	if err != nil {
		return 0, err
	}
	charset := "utf8mb4"
	if exists != "0" {
		if !o.Replace {
			return 0, fmt.Errorf("database %s exists; restore under another name or choose to replace it", target)
		}
		// The dump does not hold the default character set and collation of the
		// database; new tables would differ from the old ones.
		if v, err := s.Query(ctx, "SELECT CONCAT(default_character_set_name, ' COLLATE ', default_collation_name) FROM information_schema.schemata WHERE schema_name = '"+strings.NewReplacer(`\`, `\\`, "'", "''").Replace(target)+"'"); err == nil && charsetRe.MatchString(v) {
			charset = v
		}
		o.Log("dropping the existing database", "database", target)
		if _, err := s.Query(ctx, "DROP DATABASE "+q); err != nil {
			return 0, err
		}
	}
	if _, err := s.Query(ctx, "CREATE DATABASE "+q+" CHARACTER SET "+charset); err != nil {
		return 0, err
	}
	o.Log("loading the dump", "database", target)
	var in io.Reader = f
	if s.gtidOn() {
		// Dumps made before 0.78 on a GTID server carry the GTID set.
		in = newGTIDPurgedFilter(f)
	}
	// The dump comes from the storage: in binary mode the client runs no
	// commands of its own from it ("\! command" is a shell command as root).
	err = run(ctx, in, io.Discard, s.tool["client"], "--binary-mode", "--local-infile=0", "--default-character-set=utf8mb4", "--", target)
	if err != nil {
		return 0, fmt.Errorf("load the dump into %s: %w", target, err)
	}
	if len(binlogs) == 0 {
		return 0, nil
	}
	// Replay the changes of this database after the dump, renamed to the
	// target. The replay itself is not written to the binary log. The filters
	// are not enough to keep other databases untouched: see replayUser.
	// --database filters by the original name in MariaDB, by the rewritten
	// one in MySQL.
	filter := target
	if s.MariaDB {
		filter = o.Database
	}
	args := []string{"--start-position=" + startPos, "--database=" + filter}
	// Also with GTIDs off: mysqlbinlog then sets GTID_NEXT='ANONYMOUS' before
	// each transaction, and when one is left out (replayUser) the next SET
	// fails, because the session still holds the unused one.
	if !s.MariaDB && !strings.HasPrefix(filepath.Base(s.tool["binlog"]), "mariadb") {
		args = append(args, "--skip-gtids")
	}
	if target != o.Database {
		args = append(args, "--rewrite-db="+o.Database+"->"+target)
		if !s.MariaDB {
			// MySQL filters by the new name. A database of that name that was
			// there before (an earlier copy) is in the logs too: its changes
			// get a name the filter leaves out.
			args = append(args, "--rewrite-db="+target+"->"+replayPrefix+"unused")
		}
	}
	if !o.StopAt.IsZero() {
		args = append(args, "--stop-datetime="+o.StopAt.Local().Format("2006-01-02 15:04:05"))
	}
	args = append(args, binlogs...)
	o.Log("replaying binary logs", "files", len(binlogs))
	skipped, err := user.replay(ctx, args, target == o.Database)
	if err != nil {
		return 0, fmt.Errorf("replay the binary logs: %w", err)
	}
	if o.Note != nil {
		var notes []string
		if skipped > 0 {
			notes = append(notes, fmt.Sprintf("statements in the binary logs about accounts, the server or other databases were left out: %d", skipped))
		}
		if s.BinlogFormat != "" && s.BinlogFormat != "ROW" {
			// mysqlbinlog filters logged statements by the default database.
			notes = append(notes, "the binary log format is "+s.BinlogFormat+": changes made as database.table from a session with another default database are missing; check the data, and set binlog_format=ROW for later backups")
		}
		if len(notes) > 0 {
			o.Note(strings.Join(notes, "; "))
		}
	}
	return len(binlogs), nil
}

var charsetRe = regexp.MustCompile(`^[a-z0-9_]+ COLLATE [a-z0-9_]+$`)

// ChainStep decides about the stored binary logs b for the replay of a dump
// begun at start: want is the next log needed, more tells that some were
// taken already. use: they follow. end: they are of a later numbering
// (RESET MASTER, a new server), and nothing after them belongs to the dump
// either, whatever its number (0.80). For the console too.
func ChainStep(start time.Time, want string, more bool, b *repo.SQLDatabase) (use, end bool) {
	if !start.IsZero() && b.Finish.Before(start) {
		return false, false // stored before the dump: maybe an earlier numbering
	}
	if numberedAnew(want, b.LastLSN) {
		// Older than needed: from a log backup that began before the dump,
		// or numbered anew.
		return false, more || !start.IsZero() && b.Start.After(start)
	}
	if more && numberedAnew(want, b.FirstLSN) {
		return false, true // goes back behind what was stored already
	}
	return true, false
}

func find(sn *repo.Snapshot, name string) *repo.SQLDatabase {
	if sn == nil || sn.SQL == nil {
		return nil
	}
	for i := range sn.SQL.Databases {
		if sn.SQL.Databases[i].Name == name {
			return &sn.SQL.Databases[i]
		}
	}
	return nil
}

func containsFold(list []string, s string) bool {
	for _, x := range list {
		if strings.EqualFold(x, s) {
			return true
		}
	}
	return false
}

func safeName(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r < 32 {
			return '_'
		}
		return r
	}, s)
}

// validBinlogName tells whether n can be a binary log of the server whose logs
// begin with base: the agent copies it as root, and what the server answers is
// in the hands of whoever controls the mysql account.
func validBinlogName(n, base string) bool {
	num, ok := strings.CutPrefix(n, filepath.Base(base)+".")
	return ok && base != "" && num != "" && strings.Trim(num, "0123456789") == ""
}

// regularFile fails unless p is a regular file itself (not a link to one).
func regularFile(p string) error {
	fi, err := os.Lstat(p)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", p)
	}
	return nil
}

// copyFile copies a file of the server, which the mysql account can replace:
// neither name is followed when it is a link.
func copyFile(src, dst string) error {
	in, err := os.OpenFile(src, os.O_RDONLY|oNoFollow, 0) // #nosec G304 -- a binary log of the server
	if err != nil {
		return err
	}
	defer in.Close()
	if fi, err := in.Stat(); err != nil {
		return err
	} else if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", src)
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL|oNoFollow, 0o600) // #nosec G304 -- a new file in the agent's working folder
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// StoredState returns, from the snapshots of a job, the binary log stored
// last and the oldest one the full backups need. It goes through them in the
// order they were made: when the server starts numbering anew, what counts is
// the numbering since then, not the highest number there ever was (0.80, S1).
func StoredState(sns []*repo.Snapshot) (previous, from string) {
	// A dump counts from its start: its position is from then, and logs may
	// have been stored while it ran.
	type point struct {
		at  time.Time
		log string // binary log stored up to here, or
		pos string // binary log a dump starts in
	}
	var points []point
	for _, sn := range sns {
		if sn.SQL == nil || sn.SQL.Engine != "mysql" {
			continue
		}
		for _, d := range sn.SQL.Databases {
			p := point{at: d.Start}
			if d.Name == Binlog {
				p.at, p.log = d.Finish, d.LastLSN
			} else if p.pos, _, _ = strings.Cut(d.FirstLSN, ":"); p.pos == "" {
				continue
			}
			if p.at.IsZero() {
				p.at = sn.Time
			}
			points = append(points, p)
		}
	}
	slices.SortStableFunc(points, func(a, b point) int { return a.at.Compare(b.at) })
	for _, p := range points {
		last := previous
		if last == "" {
			last = from
		}
		if last != "" && numberedAnew(last, p.log+p.pos) {
			previous, from = "", ""
		}
		if p.log != "" {
			previous = p.log
		} else if from == "" || binlogLess(p.pos, from) {
			from = p.pos
		}
	}
	return previous, from
}

// numberedAnew reports whether the server cannot be writing binary log now
// after it closed (or, for a dump, reached) before: it has another base name
// or a lower number. The same name is no new numbering.
func numberedAnew(before, now string) bool {
	ib, in := strings.LastIndex(before, "."), strings.LastIndex(now, ".")
	if ib < 0 || in < 0 || before[:ib] != now[:in] {
		return before != now
	}
	return binlogLess(now, before)
}

// binlogLess orders binary log names by their number: after
// mysql-bin.999999 comes mysql-bin.1000000, which sorts first as text
// (B10). Names without a number compare as text.
func binlogLess(a, b string) bool {
	ia, ib := strings.LastIndex(a, "."), strings.LastIndex(b, ".")
	if ia >= 0 && ib >= 0 && a[:ia] == b[:ib] {
		na, ea := strconv.ParseUint(a[ia+1:], 10, 64)
		nb, eb := strconv.ParseUint(b[ib+1:], 10, 64)
		if ea == nil && eb == nil {
			return na < nb
		}
	}
	return a < b
}

// binlogsFrom returns the names that are want or a later binary log, by
// number: mysql-bin.1000000 comes after mysql-bin.999999 (a text compare
// would leave it out of the replay).
func binlogsFrom(names []string, want string) []string {
	var out []string
	for _, n := range names {
		if !binlogLess(n, want) {
			out = append(out, n)
		}
	}
	return out
}

// BinlogLess is binlogLess for the console.
func BinlogLess(a, b string) bool { return binlogLess(a, b) }

// gtidPurgedStmt starts the statement a MySQL dump of a GTID server holds
// unless it was made with --set-gtid-purged=OFF.
var gtidPurgedStmt = []byte("SET @@GLOBAL.GTID_PURGED=")

// gtidPurgedFilter passes a dump through without its
// SET @@GLOBAL.GTID_PURGED statements (one per mysqldump pass; the GTID set
// can span several lines, the statement ends at a line ending in ";").
// Loading one into a server that has already executed those transactions
// fails before the first table.
type gtidPurgedFilter struct {
	r    *bufio.Reader
	buf  []byte
	bol  bool // the next chunk starts a line
	skip bool
	err  error
}

func newGTIDPurgedFilter(r io.Reader) *gtidPurgedFilter {
	return &gtidPurgedFilter{r: bufio.NewReaderSize(r, 64<<10), bol: true}
}

func (g *gtidPurgedFilter) Read(p []byte) (int, error) {
	for len(g.buf) == 0 {
		if g.err != nil {
			return 0, g.err
		}
		chunk, err := g.r.ReadSlice('\n')
		start := g.bol
		g.bol = err == nil
		if err == bufio.ErrBufferFull {
			err = nil
		}
		g.err = err
		if start && !g.skip && bytes.HasPrefix(chunk, gtidPurgedStmt) {
			g.skip = true
		}
		if g.skip {
			if g.bol && bytes.HasSuffix(bytes.TrimRight(chunk, "\r\n"), []byte(";")) {
				g.skip = false
			}
			continue
		}
		g.buf = append(g.buf[:0], chunk...)
	}
	n := copy(p, g.buf)
	g.buf = g.buf[n:]
	return n, nil
}
