package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/archiver"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/restorer"
)

// Backup of the console itself: every table of the database (exported in
// Go with COPY, so no pg_dump of a matching version is needed), the
// secrets key that decrypts the stored credentials, and the console's
// certificate, which agents pin. It is stored as a snapshot in a
// repository of a storage target, encrypted with the target's recovery
// key, and restored with `backupzit-server --restore-console`.

const consoleTag = "console-backup"

// consoleFiles are the files of the data directory in a console backup.
var consoleFiles = []string{SecretKeyFile, "cert.pem", "key.pem", "web/cert.pem", "web/key.pem", "web/acme-account.key"}

// tableName is what a table in a console backup may be called.
var tableName = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// consoleMeta describes a console backup.
type consoleMeta struct {
	Version    string    `json:"version"`
	Created    time.Time `json:"created"`
	Migrations []string  `json:"migrations"`
	Tables     []string  `json:"tables"` // in load order
}

// tablesInLoadOrder lists the console's tables so that every table comes
// after the tables it references.
func tablesInLoadOrder(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT table_name FROM information_schema.tables
		WHERE table_schema = current_schema() AND table_type = 'BASE TABLE' AND table_name <> 'schema_migrations' ORDER BY table_name`)
	if err != nil {
		return nil, err
	}
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	rows, err = q.Query(ctx, `SELECT DISTINCT cl.relname, ref.relname FROM pg_constraint c
		JOIN pg_class cl ON cl.oid = c.conrelid JOIN pg_class ref ON ref.oid = c.confrelid
		JOIN pg_namespace n ON n.oid = cl.relnamespace
		WHERE c.contype = 'f' AND n.nspname = current_schema() AND cl.relname <> ref.relname`)
	if err != nil {
		return nil, err
	}
	deps := map[string][]string{}
	for rows.Next() {
		var t, ref string
		if err := rows.Scan(&t, &ref); err != nil {
			rows.Close()
			return nil, err
		}
		deps[t] = append(deps[t], ref)
	}
	rows.Close()
	var out []string
	state := map[string]int{} // 1 visiting, 2 done
	var visit func(t string) error
	visit = func(t string) error {
		switch state[t] {
		case 1:
			return fmt.Errorf("tables reference each other in a cycle (%s)", t)
		case 2:
			return nil
		}
		state[t] = 1
		for _, d := range deps[t] {
			if err := visit(d); err != nil {
				return err
			}
		}
		state[t] = 2
		out = append(out, t)
		return nil
	}
	for _, t := range tables {
		if err := visit(t); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func quoteIdent(s string) string { return pgx.Identifier{s}.Sanitize() }

// exportConsole writes the database and the data directory's key files into dir.
func exportConsole(ctx context.Context, pool *pgxpool.Pool, dataDir, version, dir string) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	// One consistent view of all tables.
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	meta := consoleMeta{Version: version, Created: time.Now().UTC()}
	rows, err := tx.Query(ctx, `SELECT name FROM schema_migrations ORDER BY name`)
	if err != nil {
		return err
	}
	if meta.Migrations, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
		return err
	}
	if meta.Tables, err = tablesInLoadOrder(ctx, tx); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dir, "db"), 0o700); err != nil { // #nosec G703 -- fixed names below the console's data directory or the unpacked console backup
		return err
	}
	for _, t := range meta.Tables {
		f, err := os.OpenFile(filepath.Join(dir, "db", t+".csv"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600) // #nosec G304 G703 -- fixed names below the console's data directory or the unpacked console backup
		if err != nil {
			return err
		}
		order := ""
		var hasID bool
		_ = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM information_schema.columns WHERE table_schema=current_schema() AND table_name=$1 AND column_name='id')`, t).Scan(&hasID)
		if hasID {
			order = " ORDER BY id"
		}
		_, err = tx.Conn().PgConn().CopyTo(ctx, f, "COPY (SELECT * FROM "+quoteIdent(t)+order+") TO STDOUT WITH (FORMAT csv, HEADER true)")
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return fmt.Errorf("export %s: %w", t, err)
		}
	}
	for _, name := range consoleFiles {
		b, err := os.ReadFile(filepath.Join(dataDir, filepath.FromSlash(name))) // #nosec G304 -- fixed names below the console's data directory or the unpacked console backup
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		p := filepath.Join(dir, "files", filepath.FromSlash(name))
		_ = os.MkdirAll(filepath.Dir(p), 0o700)           // #nosec G703 -- fixed names below the console's data directory or the unpacked console backup
		if err := os.WriteFile(p, b, 0o600); err != nil { // #nosec G703 -- fixed names below the console's data directory or the unpacked console backup
			return err
		}
	}
	mb, _ := json.MarshalIndent(meta, "", "  ")
	return os.WriteFile(filepath.Join(dir, "meta.json"), mb, 0o600) // #nosec G703 -- fixed names below the console's data directory or the unpacked console backup
}

// ---- backup to a storage target

const settingConsoleBackup = "console_backup"

// ConsoleBackupSettings are set under Settings → Console backup.
type ConsoleBackupSettings struct {
	Enabled  bool  `json:"enabled"`
	TargetID int64 `json:"target_id"`
	Hour     int   `json:"hour"` // daily at this hour (local time)
	Keep     int   `json:"keep"` // number of backups kept
	// Last result.
	LastAt       time.Time `json:"last_at,omitempty"`
	LastSnapshot string    `json:"last_snapshot,omitempty"`
	LastBytes    uint64    `json:"last_bytes,omitempty"`
	LastError    string    `json:"last_error,omitempty"`
	LastRepo     string    `json:"last_repo,omitempty"`
}

func (s *Server) consoleBackupSettings(ctx context.Context) ConsoleBackupSettings {
	c := ConsoleBackupSettings{Hour: 2, Keep: 14}
	_ = s.store.GetSetting(ctx, settingConsoleBackup, &c)
	if c.Keep < 1 {
		c.Keep = 14
	}
	return c
}

// consoleRepoURL is where a target keeps console backups.
func consoleRepoURL(t Target) string { return repoURL(t, Agent{RepoDir: "backupzit-console"}) }

// BackupConsole stores a console backup on the configured target.
func (s *Server) BackupConsole(ctx context.Context) error {
	// The daily backup and Backup now share the staging folder (S13).
	if !s.consoleBackupMu.TryLock() {
		return errConsoleBackupRunning
	}
	defer s.consoleBackupMu.Unlock()
	// Counted before the look: the update holds the starts before it counts.
	s.consoleBackups.Add(1)
	defer s.consoleBackups.Add(-1)
	if s.store.startsHeld() {
		return errConsoleBackupHeld
	}
	cfg := s.consoleBackupSettings(ctx)
	err := s.backupConsole(ctx, &cfg)
	cfg.LastAt = time.Now().UTC()
	cfg.LastError = ""
	if err != nil {
		cfg.LastError = err.Error()
	}
	if serr := s.saveConsoleBackupResult(ctx, cfg, err == nil); serr != nil && err == nil {
		err = serr
	}
	detail := "backup " + cfg.LastSnapshot
	if err != nil {
		detail = "failed: " + err.Error()
		s.mailAdmins(ctx, func(l *language) (string, string) {
			return "[BackupZit] " + l.T("Backup of the console failed"),
				l.T("The daily backup of the BackupZit console failed:") + "\n\n" + err.Error() + "\n\n" + l.T("Check Settings → Console backup.") + "\n"
		})
	}
	_, _ = s.store.AppendAudit(ctx, "", "console.backup", detail, "")
	return err
}

var errConsoleBackupHeld = errors.New("the console is about to restart for an update; try again after it")

var errConsoleBackupRunning = errors.New("a console backup is running already; try again when it has finished")

// saveConsoleBackupResult stores the result of a console backup: only the
// fields the backup owns, merged into the stored settings, so that an
// administrator's change saved during the run (target, hour, keep, on/off)
// is not undone (S14). The snapshot, size and repository change only after
// a backup that worked.
func (s *Server) saveConsoleBackupResult(ctx context.Context, cfg ConsoleBackupSettings, ok bool) error {
	res := map[string]any{"last_at": cfg.LastAt, "last_error": cfg.LastError}
	if ok {
		res["last_snapshot"], res["last_bytes"], res["last_repo"] = cfg.LastSnapshot, cfg.LastBytes, cfg.LastRepo
	}
	b, err := json.Marshal(res)
	if err != nil {
		return err
	}
	_, err = s.store.db.Exec(ctx, `INSERT INTO settings(key, value, updated_at) VALUES($1, $2, now())
		ON CONFLICT (key) DO UPDATE SET value = settings.value || EXCLUDED.value, updated_at = now()`, settingConsoleBackup, b)
	return err
}

func (s *Server) backupConsole(ctx context.Context, cfg *ConsoleBackupSettings) error {
	if s.dataDir == "" {
		return errors.New("the console's data directory is unknown")
	}
	t, err := s.store.GetTarget(ctx, cfg.TargetID)
	if err != nil {
		return errors.New("choose the storage target for the console backup")
	}
	if t.Kind == "local" || t.Kind == "usb" {
		return errors.New("console backups need network storage (SFTP, S3, SMB, Azure or a hardened repository), not a local path of an agent")
	}
	if t.AgentsOnly {
		return errConsoleBackupAgentsOnly
	}
	ar := targetRepository(t, consoleRepoURL(t))
	key, err := s.consoleBackupKey(ctx)
	if err != nil {
		return fmt.Errorf("console backup key: %w", err)
	}
	if err := s.prepareConsoleRepo(ctx, ar, key); err != nil {
		return err
	}
	ar.Password = key
	r, closeRepo, err := openRepository(ctx, ar, true)
	if err != nil {
		return fmt.Errorf("open repository: %w", err)
	}
	defer closeRepo()
	// The repository is the console's own now (new, or one it made): the
	// next backup does not start over.
	if id := r.Config().ID; id != "" {
		var own string
		if s.store.GetSetting(ctx, settingConsoleRepo, &own) != nil || own != id {
			if err := s.store.SetSetting(ctx, settingConsoleRepo, id); err != nil {
				return fmt.Errorf("remember the console backup repository: %w", err)
			}
		}
	}
	stage := filepath.Join(s.dataDir, "console-backup")
	_ = os.RemoveAll(stage)
	if err := os.MkdirAll(stage, 0o700); err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if err := exportConsole(ctx, s.store.db, s.dataDir, s.Version, stage); err != nil {
		return fmt.Errorf("export: %w", err)
	}
	lock, err := r.Lock(ctx, false, 10*time.Minute)
	if err != nil {
		return err
	}
	// A console backup that could not read a file is no backup: it is not
	// saved, and the run fails (S13).
	sn, err := archiver.Run(ctx, r, archiver.Options{Paths: []string{stage}, Hostname: "backupzit-console", Version: s.Version, Tags: []string{consoleTag}, CompleteOnly: true})
	_ = lock.Unlock()
	if err != nil {
		return err
	}
	if len(sn.Stats.Errors) > 0 {
		return fmt.Errorf("the console backup is incomplete and was not stored: %s", sn.Stats.Errors[0])
	}
	if _, err := r.KeepImmutable(ctx, sn); err != nil {
		return fmt.Errorf("extend immutability: %w", err)
	}
	cfg.LastSnapshot, cfg.LastBytes, cfg.LastRepo = sn.ID.String(), sn.Stats.Bytes, ar.URL
	return keepNewestConsoleBackups(ctx, r, cfg.Keep)
}

// keepNewestConsoleBackups removes the console backups beyond the newest
// keep and the newest of each of the last keep days with backups, and frees
// their space.
func keepNewestConsoleBackups(ctx context.Context, r *repo.Repository, keep int) error {
	old := func() ([]*repo.Snapshot, error) {
		sns, err := r.ListSnapshots(ctx)
		if err != nil {
			return nil, err
		}
		var mine []*repo.Snapshot
		for _, x := range sns {
			for _, tag := range x.Tags {
				if tag == consoleTag {
					mine = append(mine, x)
				}
			}
		}
		// Also the newest one of each of the last days: many backups in a row
		// (Back up now) do not push out the older ones.
		_, remove := repo.ApplyPolicy(mine, repo.RetentionPolicy{KeepLast: keep, KeepDaily: keep}, time.Local)
		return remove, nil
	}
	remove, err := old()
	if err != nil {
		return err
	}
	if len(remove) > 0 {
		lock, err := r.Lock(ctx, true, 10*time.Minute)
		if err != nil {
			return err
		}
		defer lock.Unlock()
		// The lock refreshed the index: with a damaged index file the older
		// backups stay until repair has run (prune refuses as well).
		if bad := r.DamagedIndexFiles(); len(bad) > 0 {
			return fmt.Errorf("the new backup is stored, but the older console backups were kept: the repository has %d damaged index files; run repair on it", len(bad))
		}
		// Listed again: some may have gone while this waited for the lock.
		if remove, err = old(); err != nil {
			return err
		}
		if len(remove) == 0 {
			return nil
		}
		for _, x := range remove {
			if err := r.RemoveSnapshot(ctx, x.ID); err != nil {
				return err
			}
		}
		if _, err := r.Prune(ctx, repo.PruneOptions{}); err != nil {
			return fmt.Errorf("free space of old console backups: %w", err)
		}
	}
	return nil
}

// consoleBackupLoop runs the daily console backup.
func (s *Server) consoleBackupLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Minute):
		}
		cfg := s.consoleBackupSettings(ctx)
		now := time.Now()
		due := time.Date(now.Year(), now.Month(), now.Day(), cfg.Hour, 0, 0, 0, now.Location())
		if s.store.startsHeld() || !cfg.Enabled || now.Before(due) || cfg.LastAt.After(due) && cfg.LastAt.Before(now.Add(clockSlack)) {
			continue
		}
		if err := s.BackupConsole(ctx); err != nil {
			s.log.Error("console backup", "err", err)
		}
	}
}

// ---- restore (backupzit-server --restore-console)

// RestoreConsole restores the latest (or the given) console backup of r
// into the database and the data directory. The database is emptied first.
func RestoreConsole(ctx context.Context, dbURL, dataDir string, r *repo.Repository, snapshot string, logf func(string, ...any)) (*repo.Snapshot, error) {
	sns, skipped, err := r.ListReadableSnapshots(ctx)
	if err != nil {
		return nil, err
	}
	for _, x := range skipped {
		logf("a snapshot cannot be read and is left out: %s", x)
	}
	var sn *repo.Snapshot
	for _, x := range sns {
		isConsole := false
		for _, t := range x.Tags {
			isConsole = isConsole || t == consoleTag
		}
		if isConsole && (snapshot == "" || snapshot == "latest" || strings.HasPrefix(x.ID.String(), snapshot)) && (sn == nil || x.Time.After(sn.Time)) {
			sn = x
		}
	}
	if sn == nil {
		return nil, errors.New("no console backup found in this repository")
	}
	logf("restoring console backup %s from %s", sn.ID.Short(), sn.Time.Local().Format("2006-01-02 15:04"))
	tmp, err := os.MkdirTemp("", "bz-console-restore-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	st, err := restorer.Run(ctx, r, sn, restorer.Options{Target: tmp, Verify: true})
	if err != nil {
		return nil, fmt.Errorf("read the backup: %w", err)
	}
	if len(st.Errors) > 0 {
		// Before the database is emptied for it.
		return nil, fmt.Errorf("the console backup cannot be read completely, nothing was changed; try an older one: %s", strings.Join(st.Errors[:min(len(st.Errors), 5)], "; "))
	}
	// The files lie below the original staging path; find meta.json.
	var root string
	_ = filepath.WalkDir(tmp, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && d.Name() == "meta.json" && root == "" {
			root = filepath.Dir(p)
		}
		return nil
	})
	if root == "" {
		return nil, errors.New("the backup holds no console data")
	}
	if err := restoreConsoleRoot(ctx, dbURL, dataDir, root, logf); err != nil {
		return nil, err
	}
	return sn, nil
}

// restoreConsoleRoot loads an exported console (meta.json, db/, files/)
// into the database and the data directory.
func restoreConsoleRoot(ctx context.Context, dbURL, dataDir, root string, logf func(string, ...any)) error {
	var meta consoleMeta
	b, err := os.ReadFile(filepath.Join(root, "meta.json")) // #nosec G304 -- fixed names below the console's data directory or the unpacked console backup
	if err != nil || json.Unmarshal(b, &meta) != nil {
		return errors.New("the console backup is damaged (meta.json)")
	}
	if err := importConsoleDB(ctx, dbURL, root, meta, logf); err != nil {
		return err
	}
	// The audit chain is now the one of the backup: the head kept next to
	// the secrets key belongs to the replaced database and would report
	// its newer entries as deleted. The next entry sets it again.
	_ = os.Remove(filepath.Join(dataDir, "audit-head.json"))
	for _, name := range consoleFiles {
		data, err := os.ReadFile(filepath.Join(root, "files", filepath.FromSlash(name))) // #nosec G304 -- fixed names below the console's data directory or the unpacked console backup
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		mode := os.FileMode(0o600)
		if strings.HasSuffix(name, "cert.pem") {
			mode = 0o644
		}
		if err := writeDataFile(dataDir, name, data, mode); err != nil {
			return err
		}
		logf("restored %s", name)
	}
	return nil
}

// writeDataFile writes a file of the console's data directory as a new
// file, owned like the directory (S18). The restore runs as root, but the
// directory belongs to the service user: a link the service user put in
// place of the file (or of the folder web) must not make root write, and
// then give to the service user, a file elsewhere (/etc/shadow). Whatever
// is in the file's place is removed (a link itself, not what it points to),
// the file is created exclusively inside the opened directory, which never
// leads out of it, and its owner is set on the open file.
func writeDataFile(dataDir, name string, data []byte, mode os.FileMode) error {
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return err
	}
	defer root.Close()
	rel := filepath.FromSlash(name)
	if d := filepath.Dir(rel); d != "." {
		if fi, err := root.Lstat(d); err == nil && !fi.IsDir() {
			// Not a folder (a link): set aside, a new folder is made.
			if err := root.Remove(d); err != nil {
				return fmt.Errorf("%s is not a folder: %w", filepath.Join(dataDir, d), err)
			}
		}
		if err := root.Mkdir(d, 0o700); err == nil {
			if f, err := root.Open(d); err == nil {
				matchOwnerFile(f, dataDir)
				_ = f.Close()
			}
		} else if !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	if err := root.Remove(rel); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("replace %s: %w", filepath.Join(dataDir, rel), err)
	}
	f, err := root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	matchOwnerFile(f, dataDir)
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// importConsoleDB replaces the database's contents with the backup.
func importConsoleDB(ctx context.Context, dbURL, root string, meta consoleMeta, logf func(string, ...any)) error {
	known := map[string]bool{}
	entries, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		return err
	}
	for _, e := range entries {
		known[e.Name()] = true
	}
	for _, m := range meta.Migrations {
		if !known[m] {
			return fmt.Errorf("the backup was made by a newer BackupZit (%s, database step %s); install that version or newer first", meta.Version, m)
		}
	}
	for _, t := range meta.Tables { // before anything is dropped
		if !tableName.MatchString(t) {
			return fmt.Errorf("the console backup is damaged (table %q)", t)
		}
		if _, err := os.Stat(filepath.Join(root, "db", t+".csv")); err != nil {
			return fmt.Errorf("the console backup is damaged, nothing was changed (table %s: %w)", t, err)
		}
	}
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	// Empty the database: drop the console's tables.
	rows, err := pool.Query(ctx, `SELECT table_name FROM information_schema.tables WHERE table_schema = current_schema() AND table_type = 'BASE TABLE'`)
	if err != nil {
		return err
	}
	existing, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, t := range existing {
		if _, err := pool.Exec(ctx, "DROP TABLE IF EXISTS "+quoteIdent(t)+" CASCADE"); err != nil {
			return fmt.Errorf("empty the database: %w", err)
		}
	}
	// Recreate the schema as it was at the backup, load the data, then
	// bring the schema up to this version.
	if err := migrateNames(ctx, pool, meta.Migrations); err != nil {
		return err
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	for _, t := range meta.Tables {
		if !tableName.MatchString(t) {
			return fmt.Errorf("the console backup is damaged (table %q)", t)
		}
		f, err := os.Open(filepath.Join(root, "db", t+".csv")) // #nosec G304 -- fixed names below the console's data directory or the unpacked console backup
		if err != nil {
			return fmt.Errorf("backup of table %s: %w", t, err)
		}
		header, _ := readLine(f)
		_, _ = f.Seek(0, io.SeekStart)
		cols := strings.Split(strings.TrimSpace(header), ",")
		for i, c := range cols {
			cols[i] = quoteIdent(strings.Trim(c, `"`))
		}
		_, err = conn.Conn().PgConn().CopyFrom(ctx, f, "COPY "+quoteIdent(t)+" ("+strings.Join(cols, ",")+") FROM STDIN WITH (FORMAT csv, HEADER true)")
		_ = f.Close()
		if err != nil {
			return fmt.Errorf("load table %s: %w", t, err)
		}
	}
	// Sequences continue after the restored IDs.
	srows, err := pool.Query(ctx, `SELECT table_name, column_name, pg_get_serial_sequence(quote_ident(table_name), column_name)
		FROM information_schema.columns WHERE table_schema = current_schema() AND column_default LIKE 'nextval(%'`)
	if err != nil {
		return err
	}
	type seq struct{ table, col, seq string }
	var seqs []seq
	for srows.Next() {
		var x seq
		var s *string
		if err := srows.Scan(&x.table, &x.col, &s); err != nil {
			srows.Close()
			return err
		}
		if s != nil {
			x.seq = *s
			seqs = append(seqs, x)
		}
	}
	srows.Close()
	for _, x := range seqs {
		q := fmt.Sprintf("SELECT setval(%s, COALESCE((SELECT max(%s) FROM %s), 0) + 1, false)",
			quoteLiteral(x.seq), quoteIdent(x.col), quoteIdent(x.table))
		if _, err := pool.Exec(ctx, q); err != nil {
			return fmt.Errorf("sequence of %s: %w", x.table, err)
		}
	}
	logf("database restored (%d tables); applying the database steps of this version", len(meta.Tables))
	if err := migrate(ctx, pool); err != nil {
		return err
	}
	n, err := dropPendingWork(ctx, pool)
	if err != nil {
		return fmt.Errorf("cancel the work that was pending when the backup was made: %w", err)
	}
	if n > 0 {
		logf("%d runs and requests that were pending when the backup was made were cancelled", n)
	}
	return dropOldAccess(ctx, pool, logf)
}

// dropOldAccess ends the access a restored database brings back although it
// may have been revoked after the backup: sessions, codes for new agents and
// for FullZit. API tokens and FullZit connections stay, as scripts and
// monitoring use them, and are listed for the administrator to check.
func dropOldAccess(ctx context.Context, pool *pgxpool.Pool, logf func(string, ...any)) error {
	for _, q := range []string{`DELETE FROM sessions`, `DELETE FROM enrollment_tokens`, `DELETE FROM fullzit_connect_codes`} {
		if _, err := pool.Exec(ctx, q); err != nil {
			return fmt.Errorf("end the sessions and codes of the backup: %w", err)
		}
	}
	logf("everybody signs in again; enrollment and recovery codes from before the restore no longer work: create new ones, also for recovery media that carry a code")
	rows, err := pool.Query(ctx, `SELECT 'API token ' || quote_literal(t.name) || ' of ' || u.username FROM api_tokens t JOIN users u ON u.id=t.user_id
			WHERE t.connection_id IS NULL AND (t.expires_at IS NULL OR t.expires_at > now())
		UNION ALL SELECT 'FullZit connection ' || quote_literal(c.origin) FROM fullzit_connections c ORDER BY 1`)
	if err != nil {
		return fmt.Errorf("list the API tokens: %w", err)
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("list the API tokens: %w", err)
	}
	if len(list) > 0 {
		logf("these work again as when the backup was made; revoke in the console what was revoked since then:")
		for _, x := range list {
			logf("  %s", x)
		}
	}
	return nil
}

// The texts of what dropPendingWork ended.
const (
	noteRestoredQueued  = "The console was restored from a backup in which this run was still waiting; it was not started. Start it again if it is still needed."
	noteRestoredRunning = "The console was restored from a backup in which this run was still in progress; how it ended is not known."
	noteRestoredRequest = "The console was restored from a backup; request the change again if it is still needed."
)

// dropPendingWork ends what was pending in a restored database (L5): it is
// as old as the backup, and a restore over a machine or an uninstall from
// then must not be handed to an agent again, nor an old request be
// approved. Runs that were in progress count as given up: an agent that
// really still works on one can report its result (stale_failed). Nothing
// is mailed about them.
func dropPendingWork(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	var n int64
	for _, q := range []struct{ sql, note string }{
		{`UPDATE runs SET status='cancelled', finished_at=now(), message=$1, notified=true, chat_notified=true WHERE status='queued'`, noteRestoredQueued},
		{`UPDATE runs SET status='failed', stale_failed=true, finished_at=now(), message=$1, notified=true, chat_notified=true WHERE status='running'`, noteRestoredRunning},
		{`UPDATE approvals SET status='cancelled', decided_at=now(), note=$1, ` + approvalWithoutSecrets + ` WHERE status='pending'`, noteRestoredRequest},
	} {
		ct, err := pool.Exec(ctx, q.sql, q.note)
		if err != nil {
			return n, err
		}
		n += ct.RowsAffected()
	}
	// The uninstalls these removals waited for will not run, and what an
	// old console was deleting is not deleted now.
	_, err := pool.Exec(ctx, `DELETE FROM agent_removals; DELETE FROM repo_cleanups`)
	return n, err
}

func quoteLiteral(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func readLine(r io.Reader) (string, error) {
	var b bytes.Buffer
	one := make([]byte, 1)
	for {
		n, err := r.Read(one)
		if n == 1 {
			if one[0] == '\n' {
				return b.String(), nil
			}
			b.WriteByte(one[0])
		}
		if err != nil {
			return b.String(), err
		}
	}
}

// openRepository opens (or with create, initializes) a target's repository.
func openRepository(ctx context.Context, rs api.Repository, create bool) (*repo.Repository, func(), error) {
	be, cleanup, err := openBackend(ctx, rs)
	if err != nil {
		return nil, nil, err
	}
	r, err := repo.Open(ctx, be, repo.Password(rs.Password))
	if errors.Is(err, repo.ErrNotInitialized) && create {
		r, err = repo.Init(ctx, be, repo.Password(rs.Password))
	}
	if err != nil {
		_ = be.Close()
		cleanup()
		return nil, nil, err
	}
	return r, func() { _ = r.Close(); cleanup() }, nil
}

// openBackend opens the storage of a target's repository; cleanup removes
// a temporary key file.
func openBackend(ctx context.Context, rs api.Repository) (backend.Backend, func(), error) {
	opts := backend.Options{SFTPPassword: rs.SFTPPassword, SFTPHostKey: rs.SFTPHostKey,
		S3AccessKey: rs.S3AccessKey, S3SecretKey: rs.S3SecretKey, S3Region: rs.S3Region, S3LockDays: rs.S3LockDays,
		SMBPassword: rs.SMBPassword, SMBDomain: rs.SMBDomain,
		HardenedKey: rs.HardenedKey, HardenedFingerprint: rs.HardenedFingerprint,
		AzureKey: rs.AzureKey, AzureSAS: rs.AzureSAS, Uploads: rs.Uploads}
	cleanup := func() {}
	if rs.SFTPKey != "" {
		f, err := os.CreateTemp("", "bz-key-*")
		if err != nil {
			return nil, nil, err
		}
		_, _ = f.Write([]byte(rs.SFTPKey))
		_ = f.Close()
		opts.SFTPKeyFile = f.Name()
		cleanup = func() { _ = os.Remove(f.Name()) }
	}
	be, err := backend.Open(ctx, rs.URL, opts)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	return be, cleanup, nil
}

// StartConsoleBackup runs the daily backup of the console.
func (s *Server) StartConsoleBackup(ctx context.Context, dataDir string) {
	s.dataDir = dataDir
	go s.consoleBackupLoop(ctx)
}

// ---- Settings → Console backup

// errConsoleBackupAgentsOnly: the console writes its backup itself, so it
// must reach the storage (#63).
var errConsoleBackupAgentsOnly = errors.New("console backups need storage the console reaches; this storage target is reachable by agents only")

type consoleBackupPage struct {
	ConsoleBackupSettings
	Targets []Target // network targets the console reaches
	RepoURL string
	Kind    string // kind of the chosen target: the restore steps show only its credentials
	// KeyOutside: the secrets key comes from the environment, so it is in no
	// console backup.
	KeyOutside bool
}

func (s *Server) consoleBackupPage(ctx context.Context) consoleBackupPage {
	p := consoleBackupPage{ConsoleBackupSettings: s.consoleBackupSettings(ctx), KeyOutside: os.Getenv(secretKeyEnv) != ""}
	targets, _ := s.store.ListTargets(ctx)
	for _, t := range targets {
		if t.Kind != "local" && t.Kind != "usb" && !t.AgentsOnly {
			p.Targets = append(p.Targets, t)
			if t.ID == p.TargetID {
				p.RepoURL, p.Kind = consoleRepoURL(t), t.Kind
			}
		}
	}
	return p
}

func (s *Server) handleConsoleBackupSettings(w http.ResponseWriter, r *http.Request, _ string) {
	const back = "/settings/console"
	// A failed read would look like "never set up" and pass as harmless.
	var stored ConsoleBackupSettings
	if err := s.store.GetSetting(r.Context(), settingConsoleBackup, &stored); err != nil {
		s.serverError(w, err)
		return
	}
	cfg := s.consoleBackupSettings(r.Context())
	before := cfg
	cfg.Enabled = r.FormValue("enabled") == "on"
	cfg.TargetID = formID(r, "target_id")
	hour, err1 := strconv.Atoi(r.FormValue("hour"))
	keep, err2 := strconv.Atoi(r.FormValue("keep"))
	if err1 != nil || err2 != nil || hour < 0 || hour > 23 || keep < 1 || keep > 365 {
		redirectErr(w, r, back, errors.New("choose an hour between 0 and 23 and keep between 1 and 365 backups"))
		return
	}
	cfg.Hour, cfg.Keep = hour, keep
	if err := s.checkConsoleBackupTarget(r.Context(), cfg); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	if what := consoleBackupWeaker(before, cfg); what != "" {
		// Like turning a job off or shortening its retention: a second user
		// with four-eyes approval, else the password (L1).
		if s.needsApproval(w, r, back, "settings.console", 0, what, consoleBackupChange{Before: before.choice(), After: cfg.choice()}) {
			return
		}
		if err := s.confirmAdmin(r); err != nil {
			redirectErr(w, r, back, err)
			return
		}
	}
	if err := s.store.SetSetting(r.Context(), settingConsoleBackup, cfg); err != nil {
		s.serverError(w, err)
		return
	}
	s.audit(r, "settings.console_backup", "enabled %v, target %d, %02d:00, keep %d", cfg.Enabled, cfg.TargetID, cfg.Hour, cfg.Keep)
	redirectMsg(w, r, back, "Console backup settings saved.")
}

// checkConsoleBackupTarget refuses to turn the console backup on without
// network storage the console reaches.
func (s *Server) checkConsoleBackupTarget(ctx context.Context, cfg ConsoleBackupSettings) error {
	if !cfg.Enabled {
		return nil
	}
	t, err := s.store.GetTarget(ctx, cfg.TargetID)
	if err != nil || t.Kind == "local" || t.Kind == "usb" {
		return errors.New("choose a network storage target for the console backup")
	}
	if t.AgentsOnly {
		return errConsoleBackupAgentsOnly
	}
	return nil
}

// consoleBackupChoice are the console backup settings an administrator
// chooses; consoleBackupChange is a change of them that waits for approval.
type consoleBackupChoice struct {
	Enabled  bool  `json:"enabled"`
	TargetID int64 `json:"target_id"`
	Hour     int   `json:"hour"`
	Keep     int   `json:"keep"`
}

type consoleBackupChange struct {
	Before consoleBackupChoice `json:"before"`
	After  consoleBackupChoice `json:"after"`
}

func (c ConsoleBackupSettings) choice() consoleBackupChoice {
	return consoleBackupChoice{Enabled: c.Enabled, TargetID: c.TargetID, Hour: c.Hour, Keep: c.Keep}
}

// consoleBackupWeaker names what a change takes from the console backup: it
// is turned off, goes to another storage, or fewer backups are kept (the
// next one deletes the others). Empty for everything else, also for the first set-up.
func consoleBackupWeaker(old, cur ConsoleBackupSettings) string {
	off := old.Enabled && !cur.Enabled
	// Another target: the backups go elsewhere from now on, and the ones
	// there are no longer looked after.
	moved := old.Enabled && cur.Enabled && old.TargetID != 0 && cur.TargetID != old.TargetID
	if !off && !moved && !(cur.Keep < old.Keep && (old.Enabled || old.LastSnapshot != "")) {
		return ""
	}
	// Everything that is saved with the approval is named, not only the part
	// that needs it.
	var what []string
	if off {
		what = append(what, "off")
	} else if cur.Enabled && !old.Enabled {
		what = append(what, "on")
	}
	if cur.Keep != old.Keep {
		what = append(what, fmt.Sprintf("keep %d → %d", old.Keep, cur.Keep))
	}
	if cur.TargetID != old.TargetID {
		what = append(what, fmt.Sprintf("storage target #%d → #%d", old.TargetID, cur.TargetID))
	}
	if cur.Hour != old.Hour {
		what = append(what, fmt.Sprintf("at %02d:00", cur.Hour))
	}
	return "console backup: " + strings.Join(what, ", ")
}

var errConsoleBackupChanged = errors.New("the console backup settings were changed after this request; request the change again")

// executeConsoleBackupChange carries out an approved change.
func (s *Server) executeConsoleBackupChange(ctx context.Context, a Approval) error {
	var c consoleBackupChange
	if err := json.Unmarshal(a.Payload, &c); err != nil {
		return err
	}
	cfg := s.consoleBackupSettings(ctx)
	if cfg.choice() != c.Before {
		return errConsoleBackupChanged
	}
	cfg.Enabled, cfg.TargetID, cfg.Hour, cfg.Keep = c.After.Enabled, c.After.TargetID, c.After.Hour, c.After.Keep
	if err := s.checkConsoleBackupTarget(ctx, cfg); err != nil {
		return err
	}
	return s.store.SetSetting(ctx, settingConsoleBackup, cfg)
}

func (s *Server) handleConsoleBackupRun(w http.ResponseWriter, r *http.Request, _ string) {
	const back = "/settings/console"
	s.audit(r, "console.backup_now", "")
	if err := s.BackupConsole(r.Context()); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	redirectMsg(w, r, back, "Console backed up.")
}

// settingConsoleKey holds the console backup's own key (sealed like the
// other secret settings).
const settingConsoleKey = "console_backup_key"

// consoleBackupKey is the key of the console backup, made on first use. The
// console backup holds the secrets key, the TLS keys and the whole
// database, so it must not open with the storage's recovery key, which
// every agent backing up to that storage receives (security review A1).
// It is shown under Settings → Console backup for safekeeping.
func (s *Server) consoleBackupKey(ctx context.Context) (string, error) {
	// A key is made only when none is stored, and never over one that
	// could not be read: the console backup is encrypted with it, and a
	// second key made by a racing caller (the key page during the first
	// backup) or after a database error would leave the backup unreadable
	// (0.72 review R2-5).
	var key string
	if err := s.store.GetSetting(ctx, settingConsoleKey, &key); err != nil {
		return "", fmt.Errorf("read the console backup key: %w", err)
	}
	if key == "" {
		if err := s.store.addSetting(ctx, settingConsoleKey, randomToken(32)); err != nil {
			return "", err
		}
		if err := s.store.GetSetting(ctx, settingConsoleKey, &key); err != nil {
			return "", fmt.Errorf("read the console backup key: %w", err)
		}
	}
	if len(key) < 32 {
		return "", errors.New("the stored console backup key is not valid")
	}
	return key, nil
}

// settingConsoleRepo holds the ID of the console backup repository this
// console used last, made with the console backup key (0.70 and newer).
const settingConsoleRepo = "console_backup_repo"

// prepareConsoleRepo makes sure the console backup goes into a repository
// that only the console backup key ever opened. Any other one is deleted
// and the backup starts a new one, with a new master key (0.70 review R3):
//   - one that opens with the storage's recovery key (before 0.69);
//   - one that opens with the console backup key only because 0.69 gave the
//     old repository a new key file: the master key below it, which every
//     agent holding the recovery key could read, stayed the same;
//   - one without encryption (an unencrypted storage before 0.69, with the
//     console's secrets in plain form).
//
// One made with the console backup key is this console's own and stays, also
// when the console backup went to other storage meanwhile and comes back
// (S3: only the last repository is remembered, and coming back deleted
// every console backup there).
//
// On immutable storage (hardened repository, S3 Object Lock) the deleted
// files stay readable through the storage's history until their retention
// ends; the documentation says so.
func (s *Server) prepareConsoleRepo(ctx context.Context, ar api.Repository, key string) error {
	be, cleanup, err := openBackend(ctx, ar)
	if err != nil {
		return fmt.Errorf("open storage: %w", err)
	}
	defer cleanup()
	defer be.Close()
	return prepareConsoleRepoOn(ctx, be, ar.Password, key, func(id string) (bool, error) {
		var own string
		if err := s.store.GetSetting(ctx, settingConsoleRepo, &own); err != nil {
			return false, err // not a missing setting: that reads as ""
		}
		return own != "" && own == id, nil
	})
}

// prepareConsoleRepoOn is prepareConsoleRepo on the open storage be;
// isOwn tells whether a repository ID is the one the console used last.
// When isOwn cannot tell (a database error), the console backup stops: deleting the
// existing console backups on a passing error would be wrong (0.75
// review S5).
func prepareConsoleRepoOn(ctx context.Context, be backend.Backend, recoveryKey, key string, isOwn func(id string) (bool, error)) error {
	startOver := func(why string) error {
		slog.Info("console backup: deleting the old console backups and starting a new repository", "why", why)
		if err := wipeRepository(ctx, be); err != nil {
			return fmt.Errorf("delete the old console backups (%s): %w", why, err)
		}
		return nil
	}
	// keepOpen: closing the repository must not close be, which startOver
	// still uses to delete the old files (#156: on SMB every console backup
	// after the first hung in that delete on the closed connection).
	r, err := repo.Open(ctx, keepOpen{be}, repo.Password(key))
	switch {
	case err == nil:
		cfg := r.Config()
		_ = r.Close()
		own, err := isOwn(cfg.ID)
		if err != nil {
			return fmt.Errorf("read which console backup repository is the console's own: %w", err)
		}
		if own {
			return nil
		}
		replaced, err := repo.KeyReplaced(ctx, be, key, cfg.Created)
		if err != nil {
			return fmt.Errorf("read when the key of the console backup repository was made: %w", err)
		}
		if !replaced {
			return nil
		}
		return startOver("made before 0.70 with a master key the recovery key could open")
	case errors.Is(err, repo.ErrNotInitialized):
		return nil
	case errors.Is(err, repo.ErrWrongPassword) && recoveryKey != "":
		old, oerr := repo.Open(ctx, keepOpen{be}, repo.Password(recoveryKey))
		if oerr != nil {
			return fmt.Errorf("the console backup folder opens neither with the console backup key nor with the storage's recovery key: %w", oerr)
		}
		_ = old.Close()
		return startOver("encrypted with the storage's recovery key")
	case errors.Is(err, repo.ErrNotEncrypted):
		return startOver("not encrypted")
	}
	return fmt.Errorf("open repository: %w", err)
}

// wipeRepository deletes every file of a repository.
func wipeRepository(ctx context.Context, be backend.Backend) error {
	for _, dir := range []string{"snapshots", "index", "data", "keys", "locks"} {
		names, err := be.List(ctx, dir)
		if err != nil {
			return err
		}
		for _, n := range names {
			if err := be.Remove(ctx, n); err != nil && !errors.Is(err, backend.ErrNotFound) {
				return err
			}
		}
	}
	if err := be.Remove(ctx, "config"); err != nil && !errors.Is(err, backend.ErrNotFound) {
		return err
	}
	return nil
}

// handleConsoleKey serves POST /settings/console/key: shows the console
// backup key after the administrator confirmed with password or 2FA code.
func (s *Server) handleConsoleKey(w http.ResponseWriter, r *http.Request, user string) {
	const back = "/settings/console"
	if err := s.confirmAdmin(r); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	key, err := s.consoleBackupKey(r.Context())
	if err != nil {
		s.serverError(w, err)
		return
	}
	s.log.Warn("console backup key displayed", "user", user, "remote", s.guard.ClientIP(r))
	s.audit(r, "console.backup_key", "console backup key displayed")
	s.render(w, r, "consolekey", pageData{Title: "Console backup key", Nav: "settings", User: user,
		Data: map[string]any{"Key": key, "RepoURL": s.consoleBackupPage(r.Context()).RepoURL}})
}
