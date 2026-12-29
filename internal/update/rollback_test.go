package update

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// rollbackRun is the machine a rollback works on: the state of the database
// and of the service, and the commands in order.
type rollbackRun struct {
	t        *testing.T
	a        *Applier
	calls    []string
	db       string // "new", "empty", "old"
	enabled  bool
	running  bool
	fail     map[string]error  // by the beginning of the command
	out      map[string]string // likewise
	onlyCall func(cmd string)
}

func newRollback(t *testing.T) *rollbackRun {
	t.Helper()
	var up atomic.Bool
	r := newRelease(t, "0.28.0")
	a, _ := setupApply(t, r, &up)
	a.HealthWait = 1
	x := &rollbackRun{t: t, a: a, db: "new", enabled: true, running: true, fail: map[string]error{}, out: map[string]string{}}
	a.Run = x.run
	old := restoreRetry
	restoreRetry = 0
	t.Cleanup(func() { restoreRetry = old })
	return x
}

func (x *rollbackRun) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := strings.Join(append([]string{name}, args...), " ")
	x.calls = append(x.calls, cmd)
	if x.onlyCall != nil {
		x.onlyCall(cmd)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var out []byte
	for p, s := range x.out {
		if strings.HasPrefix(cmd, p) {
			out = []byte(s)
		}
	}
	for p, err := range x.fail {
		if strings.HasPrefix(cmd, p) {
			return out, err
		}
	}
	switch {
	case strings.HasPrefix(cmd, "dpkg"):
		x.enabled = true // the package does
	case strings.Contains(cmd, "DROP TABLE"):
		if x.enabled {
			x.t.Error("the database is emptied while the console starts with the computer")
		}
		if x.running {
			x.t.Error("the database is emptied under a running console")
		}
		if _, err := os.Stat(x.a.notePath()); err != nil {
			x.t.Error("the database is emptied without a note of what to do")
		}
		x.db = "empty"
	case strings.HasPrefix(cmd, "env LC_ALL=C pg_restore"):
		x.db = "old"
	case strings.HasPrefix(cmd, "systemctl disable"):
		x.enabled = false
	case strings.HasPrefix(cmd, "systemctl enable"):
		x.enabled = true
	case strings.HasPrefix(cmd, "systemctl stop"):
		x.running = false
	case strings.HasPrefix(cmd, "systemctl start"):
		x.running = true
	case strings.HasPrefix(cmd, "systemctl restart"):
		x.running = true
		return nil, errors.New("the new version does not start")
	}
	if x.running && x.db == "empty" {
		x.t.Errorf("the console runs on an empty database after %s", cmd)
	}
	return out, nil
}

func (x *rollbackRun) want(res *Result, status, db string, runs bool) {
	x.t.Helper()
	_, err := os.Stat(x.a.notePath())
	if res.Status != status || x.db != db || x.enabled != runs || x.running != runs || (err != nil) != runs {
		x.t.Errorf("%s, database %s, enabled %v, running %v, note %v\n%s\n%s", res.Status, x.db, x.enabled, x.running, err == nil, res.Message, strings.Join(x.calls, "\n"))
	}
}

func TestRollbackDisablesConsoleFirst(t *testing.T) {
	x := newRollback(t)
	res, _ := x.a.Apply(t.Context())
	x.want(res, "rolled-back", "old", true)
	i := slices.IndexFunc(x.calls, func(c string) bool { return strings.Contains(c, "DROP TABLE") })
	if i < 2 || x.calls[i-1] != "sync" || x.calls[i-2] != "systemctl disable backupzit-server" {
		t.Errorf("before the drop:\n%s", strings.Join(x.calls, "\n"))
	}
}

// An order to stop ends the update, not the way back.
func TestRollbackGoesOnAfterStop(t *testing.T) {
	for _, at := range []string{"dpkg", "systemctl restart", "systemctl stop", "systemctl disable", "psql", "env"} {
		x := newRollback(t)
		ctx, cancel := context.WithCancel(t.Context())
		x.onlyCall = func(cmd string) {
			if strings.HasPrefix(cmd, at) {
				cancel()
			}
		}
		res, _ := x.a.Apply(ctx)
		t.Log(at)
		x.want(res, "rolled-back", "old", true)
	}
}

func TestRollbackThatCannotFinish(t *testing.T) {
	broken := errors.New("exit status 1")
	const ignored = "pg_restore: warning: errors ignored on restore: 1\n"
	for name, c := range map[string]struct {
		fail map[string]error
		out  map[string]string
		db   string
		runs bool
	}{
		"nothing comes back": {map[string]error{"env": broken}, nil, "empty", false},
		"only some tables": {map[string]error{"env": broken}, map[string]string{"psql": "3\n",
			"env": "pg_restore: error: COPY failed for table \"runs\": ERROR:  no space left\n" + ignored}, "empty", false},
		"an index is missing": {map[string]error{"env": broken}, map[string]string{"psql": "3\n",
			"env": "pg_restore: error: could not execute query: ERROR:  no space left\nCommand was: CREATE INDEX runs_job ON public.runs USING btree (job_id);\n" + ignored}, "empty", false},
		"broken off":                {map[string]error{"env": broken}, map[string]string{"psql": "3\n", "env": "pg_restore: error: error returned by PQputCopyData: server closed the connection unexpectedly\n"}, "empty", false},
		"cannot be disabled":        {map[string]error{"systemctl disable": broken}, nil, "new", true},
		"backup cannot be read":     {map[string]error{"pg_restore": broken}, nil, "new", true},
		"tables cannot be dropped":  {map[string]error{"psql --no-psqlrc --quiet --set": broken}, map[string]string{"psql": "3\n"}, "new", true},
		"console cannot be stopped": {map[string]error{"systemctl stop": broken}, map[string]string{"systemctl show": "active\n"}, "new", true},
	} {
		t.Run(name, func(t *testing.T) {
			x := newRollback(t)
			x.fail, x.out = c.fail, c.out
			res, _ := x.a.Apply(t.Context())
			x.want(res, "failed", c.db, c.runs)
			note, _ := os.ReadFile(x.a.notePath())
			if !c.runs && (!strings.Contains(res.Message, restoreNote) || !strings.Contains(string(note), res.DBBackup) || !strings.Contains(string(note), "systemctl enable --now backupzit-server")) {
				t.Errorf("nobody is told what to do: %s\n%s", res.Message, note)
			}
		})
	}

	// A statement that does not matter.
	x := newRollback(t)
	x.fail = map[string]error{"env": broken}
	x.out = map[string]string{"psql": "3\n", "env": "pg_restore: error: could not execute query: ERROR:  must be owner of extension pg_trgm\nCommand was: DROP EXTENSION IF EXISTS pg_trgm;\n" + ignored}
	x.onlyCall = func(cmd string) {
		if strings.HasPrefix(cmd, "env") {
			x.db = "old"
		}
	}
	res, _ := x.a.Apply(t.Context())
	if res.Status != "failed" || !x.enabled || strings.Contains(res.Message, restoreNote) {
		t.Errorf("%+v", res)
	}
}

// A normal update never touches whether the console starts by itself, and
// settles the note of an earlier rollback.
func TestUpdateLeavesConsoleEnabled(t *testing.T) {
	var up atomic.Bool
	up.Store(true)
	r := newRelease(t, "0.28.0")
	a, calls := setupApply(t, r, &up)
	if err := os.WriteFile(a.notePath(), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := a.Apply(t.Context())
	if err != nil || res.Status != "installed" || strings.Contains(strings.Join(*calls, "\n"), "disable") {
		t.Errorf("%+v %v\n%v", res, err, *calls)
	}
	if _, err := os.Stat(a.notePath()); err == nil {
		t.Error("the note of an earlier rollback stays")
	}
}

// The package, install.sh and the login screen know the note by its name.
func TestRestoreNoteInPackage(t *testing.T) {
	for _, f := range []string{"linux/server-postinstall.sh", "linux/backupzit-server.service", "install.sh", "appliance/backupzit-appliance-boot"} {
		b, err := os.ReadFile(filepath.Join("..", "..", "packaging", filepath.FromSlash(f)))
		if err != nil || !strings.Contains(string(b), "/var/lib/backupzit-update/"+restoreNote) {
			t.Errorf("%s does not look for %s (%v)", f, restoreNote, err)
		}
	}
	b, _ := os.ReadFile("../../packaging/linux/backupzit-update.service")
	for _, want := range []string{"KillMode=mixed", "TimeoutStopSec=35min", "postgresql.service"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("backupzit-update.service without %s", want)
		}
	}
}
