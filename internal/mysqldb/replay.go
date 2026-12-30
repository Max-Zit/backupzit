package mysqldb

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Replaying binary logs into the live server is dangerous as root: the
// filters of mysqlbinlog (--database, --rewrite-db) go by the default
// database of the session, not by the names inside a statement, and DDL is
// always logged as a statement, also with binlog_format=ROW. A logged
// "TRUNCATE TABLE shop.sessions" would empty the live table while "shop" is
// restored as "shop_copy". So the replay signs in with an account of its own
// that has rights on the target database only (0.80, V1).
type replayUser struct {
	s    *Server
	name string // 'user'@'host', quoted
	conf string // option file with the sign-in
}

const (
	replayPrefix = "bzr_"
	// replayMaxAge: accounts left behind by an agent that was killed in the
	// middle of a restore go with the next one.
	replayMaxAge = 7 * 24 * time.Hour
)

// quoteSQL quotes a string for the server.
func quoteSQL(v string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, "'", `\'`).Replace(v) + "'"
}

// grantPattern is the database name in a GRANT ... ON db.*: "_" and "%" are
// wildcards there and would open other databases too, unless the server runs
// with partial_revokes, which takes the name as it is.
func grantPattern(db string, literal bool) string {
	if !literal {
		db = strings.NewReplacer(`\`, `\\`, "_", `\_`, "%", `\%`).Replace(db)
	}
	return "`" + strings.ReplaceAll(db, "`", "``") + "`"
}

// exec runs SQL from the standard input, so that a password in it is not in
// the process list. It is not written to the binary log.
func (s *Server) exec(ctx context.Context, sql string) error {
	return run(ctx, strings.NewReader("SET SESSION sql_log_bin = 0;\n"+sql+";\n"), io.Discard, s.tool["client"], "--local-infile=0")
}

// replayPrivileges are the server-wide rights the replay needs besides those
// on the database: to apply row events (BINLOG), to turn the binary log off
// for the session and to keep the DEFINER of views, triggers and routines.
// None of them gives access to another database. Every server knows some of
// them; the others are refused and left out.
var replayPrivileges = []string{
	"SUPER",
	// MySQL 8
	"SYSTEM_VARIABLES_ADMIN", "SESSION_VARIABLES_ADMIN", "BINLOG_ADMIN", "REPLICATION_APPLIER",
	"SET_USER_ID", "SET_ANY_DEFINER", "ALLOW_NONEXISTENT_DEFINER", "SYSTEM_USER",
	// MariaDB 10.5
	"BINLOG ADMIN", "BINLOG REPLAY", "SET USER", "READ_ONLY ADMIN",
}

// newReplayUser creates the account for a replay into database target; work
// is the restore's private folder.
func (s *Server) newReplayUser(ctx context.Context, target, work string) (*replayUser, error) {
	s.dropOldReplayUsers(ctx)
	host, err := s.Query(ctx, "SELECT SUBSTRING_INDEX(USER(), '@', -1)")
	if err != nil {
		return nil, err
	}
	b := make([]byte, 20)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	user := replayPrefix + strconv.FormatInt(time.Now().Unix()/60, 36) + hex.EncodeToString(b[:3]) // at most 16 characters (MySQL 5.6)
	// All kinds of characters, for servers with a password policy.
	password := "Bz-" + hex.EncodeToString(b[3:]) + "_9"
	conf := filepath.Join(work, "replay.cnf")
	if err := os.WriteFile(conf, []byte(replayConf(s.clientDefaults(ctx), user, password)), 0o600); err != nil {
		return nil, err
	}
	u := &replayUser{s: s, name: quoteSQL(user) + "@" + quoteSQL(host), conf: conf}
	literal, _ := s.Query(ctx, "SELECT @@GLOBAL.partial_revokes") // fails before MySQL 8.0.16 and on MariaDB
	if err := s.exec(ctx, "CREATE USER "+u.name+" IDENTIFIED BY "+quoteSQL(password)); err != nil {
		return nil, fmt.Errorf("create the temporary account for replaying the binary logs: %w", err)
	}
	if err := s.exec(ctx, "GRANT ALL PRIVILEGES ON "+grantPattern(target, literal == "1")+".* TO "+u.name); err != nil {
		u.drop(ctx)
		return nil, fmt.Errorf("give the temporary account its rights on %s: %w", target, err)
	}
	for _, p := range replayPrivileges {
		_ = s.exec(ctx, "GRANT "+p+" ON *.* TO "+u.name)
	}
	if err := run(ctx, nil, io.Discard, s.tool["client"], "--defaults-file="+conf, "--local-infile=0", "-e", "SET SESSION sql_log_bin = 0"); err != nil {
		u.drop(ctx)
		return nil, fmt.Errorf("sign in with the temporary account for replaying the binary logs: %w", err)
	}
	return u, nil
}

// drop removes the account, also when the restore was cancelled.
func (u *replayUser) drop(ctx context.Context) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	_ = u.s.exec(cctx, "DROP USER "+u.name)
}

func (s *Server) dropOldReplayUsers(ctx context.Context) {
	out, err := s.Query(ctx, "SELECT CONCAT(user, '@', host) FROM mysql.user WHERE user LIKE 'bzr\\_%'")
	if err != nil {
		return
	}
	for _, l := range strings.Split(out, "\n") {
		if user, host, ok := strings.Cut(strings.TrimSpace(l), "@"); ok && replayUserOld(user, time.Now()) {
			_ = s.exec(ctx, "DROP USER "+quoteSQL(user)+"@"+quoteSQL(host))
		}
	}
}

// replayUserOld tells an account of an earlier restore by the time in its
// name; one of a restore that still runs stays.
func replayUserOld(user string, now time.Time) bool {
	rest, ok := strings.CutPrefix(user, replayPrefix)
	if !ok || len(rest) <= 6 {
		return false
	}
	min, err := strconv.ParseInt(rest[:len(rest)-6], 36, 64)
	return err == nil && min > 0 && now.Sub(time.Unix(min*60, 0)) > replayMaxAge
}

// clientDefaults are the connection options root's client uses here (host,
// port, socket ... from its option files), without the sign-in.
func (s *Server) clientDefaults(ctx context.Context) []string {
	var out bytes.Buffer
	if run(ctx, nil, &out, s.tool["client"], "--print-defaults") != nil {
		return nil
	}
	return connectionOptions(out.String())
}

func connectionOptions(printed string) []string {
	var opts []string
	for _, f := range strings.Fields(printed) {
		o, ok := strings.CutPrefix(f, "--")
		if !ok {
			continue
		}
		name, _, _ := strings.Cut(o, "=")
		switch strings.ReplaceAll(name, "_", "-") {
		case "host", "port", "socket", "protocol", "ssl", "ssl-mode", "ssl-ca", "ssl-capath", "ssl-cert", "ssl-key", "ssl-verify-server-cert", "skip-ssl":
			opts = append(opts, o)
		}
	}
	return opts
}

func replayConf(opts []string, user, password string) string {
	return "[client]\n" + strings.Join(append(opts, "user="+user, "password="+password), "\n") +
		// MySQL's client signs in over TCP without TLS only with the server's key.
		"\nloose-get-server-public-key=1\n"
}

// replay feeds the output of mysqlbinlog to the server as u. When the
// database keeps its name (sameName), statements about other databases are
// left out: they are not part of this restore, and the server refuses them
// to this account. Under a new name the first refused statement ends the
// replay: it names the original database, so without it the copy would not
// be what the original was. skipped counts what was left out.
func (u *replayUser) replay(ctx context.Context, binlogArgs []string, sameName bool) (skipped int, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pr, pw := io.Pipe()
	errc := make(chan error, 1)
	go func() {
		err := run(ctx, nil, pw, u.s.tool["binlog"], binlogArgs...)
		_ = pw.CloseWithError(err)
		errc <- err
	}()
	filter := newAccountFilter(pr)
	// --binary-mode: no client commands from the logs, see Restore.
	args := []string{"--defaults-file=" + u.conf, "--binary-mode", "--local-infile=0", "--default-character-set=utf8mb4"}
	if sameName {
		args = append(args, "--force") // goes on after an error; replayErrors decides
	}
	cmd := exec.CommandContext(ctx, u.s.tool["client"], args...) // #nosec G204 -- fixed program; arguments are separate values, no shell
	cmd.Dir = "/"
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	cmd.Stdin = io.MultiReader(strings.NewReader("SET SESSION sql_log_bin = 0;\n"), filter)
	errs := &replayErrors{sameName: sameName, stop: cancel}
	cmd.Stderr = errs
	err = cmd.Run()
	_ = pr.Close()
	berr := <-errc
	errs.finish()
	switch {
	case errs.fatal != "":
		err = errors.New(errs.fatal)
		if m := clientError.FindStringSubmatch(errs.fatal); m != nil && localInfile[m[1]] {
			err = fmt.Errorf("the logs hold a LOAD DATA import, which is not repeated because it reads files of this computer. Restore to a time before it (%s)", errs.fatal)
		}
		if !sameName && errs.denied {
			err = fmt.Errorf("a logged statement names the original database (or another one) itself, so it cannot be replayed into a copy under a new name (%s). The live databases were not changed. Restore under the original name, or into another server", errs.fatal)
		}
	case errs.skipped > 0 && ctx.Err() == nil && cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 1:
		err = nil // --force ends with 1 after the refused statements
	case err != nil && errs.other != "":
		err = fmt.Errorf("%w: %s", err, errs.other)
	}
	if err == nil {
		err = berr
	}
	return errs.skipped + filter.skipped, err
}

// replayErrors reads what the client reports. It keeps little: with --force
// there can be a line for every statement of a large log.
type replayErrors struct {
	sameName bool
	stop     func()
	line     []byte
	skipped  int
	denied   bool
	fatal    string // the first error that ends the replay
	other    string // the last line that is no "ERROR nnnn"
}

// localInfile are the errors for LOAD DATA LOCAL while it is turned off.
var localInfile = map[string]bool{"1148": true, "3948": true, "4166": true}

var clientError = regexp.MustCompile(`^ERROR (\d+) \(`)

// refusedElsewhere are the server's answers to a statement on a database the
// account has no rights on (database, table, column, routine).
var refusedElsewhere = map[string]bool{"1044": true, "1142": true, "1143": true, "1370": true}

func (e *replayErrors) Write(p []byte) (int, error) {
	for _, c := range p {
		if c == '\n' {
			e.finish()
		} else if len(e.line) < 2000 {
			e.line = append(e.line, c)
		}
	}
	return len(p), nil
}

func (e *replayErrors) finish() {
	l := strings.TrimSpace(string(e.line))
	e.line = e.line[:0]
	m := clientError.FindStringSubmatch(l)
	switch {
	case l == "" || e.fatal != "":
	case m == nil:
		if !strings.Contains(l, "[Warning]") && !strings.HasPrefix(l, "WARNING") {
			e.other = l
		}
	case refusedElsewhere[m[1]] && e.sameName:
		e.skipped++
	default:
		e.fatal, e.denied = l, refusedElsewhere[m[1]]
		e.stop()
	}
}

// accountFilter leaves out the statements about accounts and the whole
// server (GRANT, CREATE USER, FLUSH, INSTALL PLUGIN ...) from the output of
// mysqlbinlog: they are logged under the default database of the session like
// any other, but are no part of a database, and repeating old ones would
// change who may sign in today.
type accountFilter struct {
	r       *bufio.Reader
	buf     []byte
	err     error
	skipped int
	bol     bool   // the next chunk starts a line
	stmt    bool   // the next line starts a statement
	skip    bool   // inside a statement that is left out
	tail    []byte // end of the line so far
}

const binlogDelimiter = "/*!*/;"

var accountStmt = regexp.MustCompile(`(?is)^\s*(/\*[^!].*?\*/\s*)*(GRANT|REVOKE|FLUSH|INSTALL|UNINSTALL|(CREATE|ALTER|DROP|RENAME)\s+(USER|ROLE|SERVER)|SET\s+(PASSWORD|DEFAULT\s+ROLE|ROLE|RESOURCE))\b`)

func newAccountFilter(r io.Reader) *accountFilter {
	return &accountFilter{r: bufio.NewReaderSize(r, 64<<10), bol: true, stmt: true}
}

func (a *accountFilter) Read(p []byte) (int, error) {
	for len(a.buf) == 0 {
		if a.err != nil {
			return 0, a.err
		}
		chunk, err := a.r.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			err = nil
		}
		a.err = err
		if len(chunk) == 0 {
			continue
		}
		if a.bol {
			a.tail = a.tail[:0]
			// Comment lines ("# at 1234") stand between statements.
			if a.stmt && chunk[0] != '#' && len(bytes.TrimSpace(chunk)) > 0 {
				a.stmt = false
				if accountStmt.Match(chunk) {
					a.skip = true
					a.skipped++
				}
			}
		}
		eol := chunk[len(chunk)-1] == '\n'
		a.tail = append(a.tail, bytes.TrimRight(chunk, "\r\n")...)
		if n := len(a.tail) - len(binlogDelimiter); n > 0 {
			a.tail = append(a.tail[:0], a.tail[n:]...)
		}
		a.bol = eol
		end := eol && string(a.tail) == binlogDelimiter
		if a.skip {
			if end {
				// The delimiter itself goes too: nothing stands before it.
				a.skip, a.stmt = false, true
			}
			continue
		}
		if end {
			a.stmt = true
		}
		a.buf = chunk
	}
	n := copy(p, a.buf)
	a.buf = a.buf[n:]
	return n, nil
}
