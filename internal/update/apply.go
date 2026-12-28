package update

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Applier installs a requested console update. It runs as root (started by
// the backupzit-update systemd path unit) and trusts nothing the console
// wrote: the manifest signature and the package checksum are verified
// again, on a copy in a directory only root can write.
type Applier struct {
	// Dir is where the console puts request.json and the package, and
	// where result.json is written.
	Dir string
	// Work is root's own directory for the verified copy, database dumps
	// and the previous binary.
	Work string
	// Binary is the installed server program (/usr/bin/backupzit-server).
	Binary string
	// CurrentVersion is the running version.
	CurrentVersion string
	// DBURL is the console's PostgreSQL database.
	DBURL string
	// HealthURL must answer 200 after the update (the sign-in page).
	HealthURL string
	// Service is the systemd unit of the console.
	Service string
	Keys    []string // nil: TrustedKeys
	// Run executes a command (tests replace it).
	Run func(ctx context.Context, name string, args ...string) ([]byte, error)
	// HealthWait is how long the new version may take to answer.
	HealthWait time.Duration
	Log        func(format string, args ...any)
	// OSFamily forces "apt" or "dnf"; Root prefixes system paths (tests).
	OSFamily string
	Root     string

	// dir is Dir, opened by Apply; all access to Dir goes through it.
	dir *os.Root
}

func runCmd(ctx context.Context, name string, args ...string) ([]byte, error) {
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput() // #nosec G204 -- fixed program; arguments are separate values, no shell
	if err != nil {
		return out, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

func (a *Applier) logf(format string, args ...any) {
	if a.Log != nil {
		a.Log(format, args...)
	}
}

// Apply handles a pending request.json, if any, and writes result.json.
func (a *Applier) Apply(ctx context.Context) (*Result, error) {
	if a.Run == nil {
		a.Run = runCmd
	}
	if a.HealthWait == 0 {
		a.HealthWait = 2 * time.Minute
	}
	// Everything in Dir goes through this handle (L-N23, see owndir.go).
	dir, err := openOwnDir(a.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		a.logf("update folder refused: %v", err)
		return nil, err
	}
	defer dir.Close()
	a.dir = dir
	var req Request
	if err := readJSONIn(dir, "request.json", &req); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		_ = dir.Remove("request.json")
		return a.finish(&Result{Status: "failed", From: a.CurrentVersion, Message: "invalid update request: " + err.Error()})
	}
	// The request is consumed in any case, so a bad one does not loop.
	_ = dir.Remove("request.json")
	if req.Action == ActionNetwork || req.Action == ActionSSH || req.Action == ActionTimeZone {
		return a.netAction(ctx, req)
	}
	if req.Action != ActionInstall {
		return a.osAction(ctx, req)
	}
	res := &Result{From: a.CurrentVersion}
	m, err := Verify(req.Manifest, req.Signature, a.Keys)
	if err != nil {
		res.Status, res.Message = "failed", err.Error()
		return a.finish(res)
	}
	res.Version = m.Version
	var f *File
	for i := range m.Files {
		if m.Files[i].Name == req.File {
			f = &m.Files[i]
		}
	}
	if f == nil || f.Kind != "server" || (f.Format != "deb" && f.Format != "rpm") {
		res.Status, res.Message = "failed", "the request names no server package of the release"
		return a.finish(res)
	}
	if m.Version == a.CurrentVersion {
		a.logf("%s is installed already", m.Version) // asked twice: its result stands
		return nil, nil
	}
	if !Newer(m.Version, a.CurrentVersion) {
		res.Status, res.Message = "failed", fmt.Sprintf("version %s is not newer than the installed %s", m.Version, a.CurrentVersion)
		return a.finish(res)
	}
	if err := os.MkdirAll(a.Work, 0o700); err != nil {
		res.Status, res.Message = "failed", err.Error()
		return a.finish(res)
	}
	// Copy the package into root's directory, then verify the copy.
	pkg := filepath.Join(a.Work, f.Name)
	if err := copyRegularIn(a.dir, f.Name, pkg); err != nil {
		res.Status, res.Message = "failed", "read the package: "+err.Error()
		return a.finish(res)
	}
	if err := CheckFile(pkg, *f); err != nil {
		_ = os.Remove(pkg)
		res.Status, res.Message = "failed", err.Error()
		return a.finish(res)
	}
	_ = a.dir.Remove(f.Name)

	conn, removePass, err := pgConnection(a.DBURL, a.Work)
	if err != nil {
		res.Status, res.Message = "failed", "database backup failed, nothing was changed: "+err.Error()
		return a.finish(res)
	}
	defer removePass()
	stamp := time.Now().UTC().Format("20060102-150405")
	dump := filepath.Join(a.Work, fmt.Sprintf("db-before-%s-%s.dump", m.Version, stamp))
	a.logf("backing up the database to %s", dump)
	if _, err := a.Run(ctx, "pg_dump", "--format=custom", "--file="+dump, "--dbname="+conn); err != nil {
		res.Status, res.Message = "failed", "database backup failed, nothing was changed: "+err.Error()
		return a.finish(res)
	}
	res.DBBackup = dump
	prev := filepath.Join(a.Work, "backupzit-server."+a.CurrentVersion)
	if err := copyRegular(a.Binary, prev); err != nil {
		res.Status, res.Message = "failed", "keep the current program: "+err.Error()
		return a.finish(res)
	}
	a.logf("installing %s", f.Name)
	install := []string{"dpkg", "-i", pkg}
	if f.Format == "rpm" {
		install = []string{"rpm", "-U", "--replacepkgs", pkg}
	}
	_, ierr := a.Run(ctx, install[0], install[1:]...)
	if ierr == nil {
		_, ierr = a.Run(ctx, "systemctl", "restart", a.Service)
	}
	if ierr == nil {
		ierr = a.healthy(ctx)
	}
	if ierr == nil {
		res.Status, res.Message = "installed", "BackupZit "+m.Version+" installed"
		// For a rollback of the next update (#133).
		if err := KeepPackage(a.keptDir(), req.Manifest, req.Signature, *f, pkg); err != nil {
			a.logf("keep the package for a later rollback: %v", err)
		}
		a.prune()
		// The appliance's login screen reflects the restarted console (it
		// shows the initial password only while that is still valid).
		if _, err := os.Stat(filepath.Join(a.Root, "/usr/local/sbin/backupzit-appliance-boot")); err == nil {
			_, _ = a.Run(ctx, "/usr/local/sbin/backupzit-appliance-boot", "issue")
		}
		return a.finish(res)
	}
	// Roll back: the package of the running version (kept from its own
	// update, checked again), the previous program and the database as it
	// was. Without the package the package manager could still name the
	// failed version, half configured (#133).
	a.logf("update failed, rolling back: %v", ierr)
	logs, _ := a.Run(ctx, "journalctl", "-u", a.Service, "-n", "15", "--no-pager")
	_, err1 := a.Run(ctx, "systemctl", "stop", a.Service)
	var err5 error
	kept, kf, kerr := KeptPackage(a.keptDir(), a.Keys, a.CurrentVersion, []string{"server"}, f.Format)
	if kerr == nil {
		a.logf("installing %s again", kf.Name)
		cmd := ReinstallCommand(kf.Format, kept)
		if _, err := a.Run(ctx, cmd[0], cmd[1:]...); err != nil {
			err5 = fmt.Errorf("install the package of %s again: %w", a.CurrentVersion, err)
		}
	} else {
		a.logf("no package to install again: %v", kerr)
	}
	err2 := copyRegular(prev, a.Binary)
	_ = os.Chmod(a.Binary, 0o755) // #nosec G302 -- executable program
	err3 := a.restoreDB(ctx, conn, dump)
	var err4 error
	if errors.Is(err3, errEmptied) {
		// A console started now would set up an empty database and take it
		// for a new installation.
		// Nor at the next start of the computer.
		_, _ = a.Run(ctx, "systemctl", "disable", a.Service)
		err4 = fmt.Errorf("the console was not started, because its database is empty. Restore it with: pg_restore --clean --if-exists --no-owner --dbname=<database> %s and then: systemctl enable --now %s", dump, a.Service)
	} else {
		_, err4 = a.Run(ctx, "systemctl", "start", a.Service)
	}
	res.Status = "rolled-back"
	res.Message = fmt.Sprintf("installing %s failed (%v); version %s and its database were restored", m.Version, ierr, a.CurrentVersion)
	switch {
	case kerr == nil && err5 == nil:
		res.Message += fmt.Sprintf(", and its package %s was installed again", kf.Name)
	case kerr != nil:
		res.Message += fmt.Sprintf("; its package could not be installed again (%v), so the package manager may still name %s: if it does, install the package of %s by hand", kerr, m.Version, a.CurrentVersion)
	}
	if e := errors.Join(err1, err5, err2, err3, err4); e != nil {
		res.Status = "failed"
		res.Message += "; the rollback had errors: " + e.Error()
	}
	if len(logs) > 0 {
		res.Message += "\n\nLog of the failed start:\n" + strings.TrimSpace(string(logs))
	}
	return a.finish(res)
}

// DropOwnTables empties the console's database before a rollback: every table,
// view and sequence of the schema that the console's own user owns. The new
// version may have made tables that the backup does not know: left there, they
// make every later update fail ("already exists"), and one that refers to an
// older table keeps pg_restore --clean from replacing that one. One statement
// for all tables, so that they may refer to each other, and no CASCADE: an
// object of somebody else that needs one of them stops the rollback instead of
// going with it.
const DropOwnTables = `DO $$
DECLARE l text;
BEGIN
  FOR l IN SELECT format('%I.%I', schemaname, viewname) FROM pg_views WHERE schemaname = current_schema() AND viewowner = current_user LOOP
    EXECUTE 'DROP VIEW ' || l;
  END LOOP;
  SELECT string_agg(c.oid::regclass::text, ', ') INTO l FROM pg_class c
    WHERE c.relnamespace = current_schema()::regnamespace AND c.relkind IN ('r', 'p') AND pg_get_userbyid(c.relowner) = current_user;
  IF l IS NOT NULL THEN EXECUTE 'DROP TABLE ' || l; END IF;
  SELECT string_agg(c.oid::regclass::text, ', ') INTO l FROM pg_class c
    WHERE c.relnamespace = current_schema()::regnamespace AND c.relkind = 'S' AND pg_get_userbyid(c.relowner) = current_user;
  IF l IS NOT NULL THEN EXECUTE 'DROP SEQUENCE ' || l; END IF;
END
$$`

// errEmptied: the tables are gone and the backup did not come back.
var errEmptied = errors.New("the database is empty")

// restoreDB puts the database back as it was before the update. The backup is
// read to its end first: a damaged one leaves the database untouched.
func (a *Applier) restoreDB(ctx context.Context, conn, dump string) error {
	if _, err := a.Run(ctx, "pg_restore", "--file="+os.DevNull, dump); err != nil {
		return fmt.Errorf("the database backup %s cannot be read, the database was not changed: %w", dump, err)
	}
	if _, err := a.Run(ctx, "psql", "--no-psqlrc", "--quiet", "--set=ON_ERROR_STOP=1", "--dbname="+conn, "--command="+DropOwnTables); err != nil {
		return fmt.Errorf("empty the database: %w", err)
	}
	// All or nothing first, and once more after a moment: a lost connection or
	// a disk that was full for a moment must not end here. The last time each
	// statement on its own: one that fails for a reason that does not matter (an
	// extension of the database administrator, a setting an older server does
	// not know) must not keep the data out.
	var err error
	for try := range 3 {
		if try > 0 {
			select {
			case <-ctx.Done():
			case <-time.After(restoreRetry):
			}
		}
		args := []string{"--clean", "--if-exists", "--no-owner"}
		if try < 2 {
			args = append(args, "--single-transaction")
		}
		if _, err = a.Run(ctx, "pg_restore", append(args, "--dbname="+conn, dump)...); err == nil {
			return nil
		}
	}
	// There is always a user: with one the data came back.
	out, qerr := a.Run(ctx, "psql", "--no-psqlrc", "--quiet", "--tuples-only", "--no-align", "--dbname="+conn, "--command=SELECT count(*) FROM users")
	if n, _ := strconv.Atoi(strings.TrimSpace(string(out))); qerr == nil && n > 0 {
		return fmt.Errorf("restore the database from %s: %w", dump, err)
	}
	return fmt.Errorf("%w; restore it from %s: %w", errEmptied, dump, err)
}

// restoreRetry is the pause before the database restore is tried again.
var restoreRetry = 10 * time.Second

func (a *Applier) finish(res *Result) (*Result, error) {
	res.Finished = time.Now().UTC()
	if res.Version == "" {
		res.Version = "?"
	}
	a.logf("update %s: %s", res.Status, res.Message)
	return res, writeJSONIn(a.dir, "result.json", res, 0o644)
}

// healthy waits until the console answers its sign-in page.
func (a *Applier) healthy(ctx context.Context) error {
	if a.HealthURL == "" {
		return nil
	}
	cl := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}}} // #nosec G402 -- local check of our own service
	deadline := time.Now().Add(a.HealthWait)
	var last error
	for time.Now().Before(deadline) {
		resp, err := cl.Get(a.HealthURL)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			err = fmt.Errorf("status %s", resp.Status)
		}
		last = err
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return fmt.Errorf("the new version did not start: %v", last)
}

// keptDir holds the package of the last successful update (#133).
func (a *Applier) keptDir() string { return filepath.Join(a.Work, "last-good") }

// prune keeps the three newest database dumps and previous programs.
func (a *Applier) prune() {
	for _, pattern := range []string{"db-before-*.dump", "backupzit-server.*"} {
		files, _ := filepath.Glob(filepath.Join(a.Work, pattern))
		sort.Slice(files, func(i, j int) bool {
			fi, _ := os.Stat(files[i])
			fj, _ := os.Stat(files[j])
			return fi != nil && fj != nil && fi.ModTime().After(fj.ModTime())
		})
		for i, f := range files {
			if i >= 3 {
				_ = os.Remove(f)
			}
		}
	}
	pkgs, _ := filepath.Glob(filepath.Join(a.Work, "*.deb"))
	rpms, _ := filepath.Glob(filepath.Join(a.Work, "*.rpm"))
	for _, p := range append(pkgs, rpms...) {
		_ = os.Remove(p)
	}
}

// errPasswordForm: the password would have to go onto the command line of
// pg_dump, where every local user can read it.
var errPasswordForm = errors.New("the database address of the console (BACKUPZIT_DB) holds a password in a form that would show in the process list; write it as postgres://user:password@host:port/database")

// pgConnection returns the database URL for pg_dump and pg_restore without
// its password, which would otherwise show in the process list to every
// local user. The password goes into a temporary 0600 password file in
// dir (root's own directory), named by libpq's passfile parameter; remove
// deletes it. An address without a password is passed on unchanged; one
// whose password cannot be taken out is refused. The errors do not quote
// the address.
func pgConnection(dbURL, dir string) (conn string, remove func(), err error) {
	remove = func() {}
	if !strings.HasPrefix(dbURL, "postgres://") && !strings.HasPrefix(dbURL, "postgresql://") {
		// "host=… user=… password=…"
		if !strings.Contains(strings.ToLower(dbURL), "password") {
			return dbURL, remove, nil
		}
		return "", remove, errPasswordForm
	}
	u, perr := url.Parse(dbURL)
	if perr != nil {
		return "", remove, errors.New("the database address of the console (BACKUPZIT_DB) is not a valid postgres:// address")
	}
	pass, _ := u.User.Password()
	q, perr := url.ParseQuery(u.RawQuery)
	if perr != nil || q.Has("sslpassword") {
		return "", remove, errPasswordForm
	}
	if q.Has("password") {
		pass = q.Get("password")
		q.Del("password")
	}
	if pass == "" {
		return dbURL, remove, nil
	}
	if strings.ContainsAny(pass, "\r\n\x00") {
		return "", remove, errors.New("the database password contains a line break, which PostgreSQL's password file cannot hold; give the console's database user another password")
	}
	f, err := os.CreateTemp(dir, ".pgpass-")
	if err != nil {
		return "", remove, err
	}
	name := f.Name()
	remove = func() { _ = os.Remove(name) }
	// Any host, port, database and user: the file is only for this URL.
	esc := strings.NewReplacer(`\`, `\\`, `:`, `\:`).Replace(pass)
	if _, err := fmt.Fprintf(f, "*:*:*:*:%s\n", esc); err != nil {
		_ = f.Close()
		remove()
		return "", func() {}, err
	}
	if err := f.Close(); err != nil {
		remove()
		return "", func() {}, err
	}
	if u.User != nil {
		u.User = url.User(u.User.Username())
	}
	q.Set("passfile", name)
	u.RawQuery = q.Encode()
	return u.String(), remove, nil
}

// copyRegular copies a regular file (no symlinks or devices).
func copyRegular(src, dst string) error {
	fi, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", src)
	}
	in, err := os.Open(src) // #nosec G304 -- files of our own update or package directory
	if err != nil {
		return err
	}
	defer in.Close()
	return copyOpened(in, fi, src, dst)
}

// copyOpened copies the opened file in, checked as fi, to dst.
func copyOpened(in *os.File, fi os.FileInfo, src, dst string) error {
	// The file opened must be the one checked: not swapped for a link or a
	// device in between (A17).
	opened, err := in.Stat()
	if err != nil {
		return err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(fi, opened) {
		return fmt.Errorf("%s changed while it was being copied", src)
	}
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600) // #nosec G304 -- files of our own update or package directory
	if err != nil {
		return err
	}
	// At most the size it had: a file that keeps growing must not fill the disk.
	n, err := io.Copy(out, io.LimitReader(in, opened.Size()))
	if err == nil && n != opened.Size() {
		err = fmt.Errorf("%s: copied %d of %d bytes", src, n, opened.Size())
	}
	if err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}
