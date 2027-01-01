//go:build !windows

package mysqldb

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// fakeMySQL puts client tools into PATH that write down what they are asked
// for; the server has a database "shop".
func fakeMySQL(t *testing.T) (said func() string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	script := `#!/bin/sh
echo "$(basename "$0") $*" >> "` + log + `"
case "$*" in
*"@@version, @@log_bin"*) printf '8.0.36\t1\t/var/lib/mysql/binlog\n' ;;
*information_schema.schemata*) echo 1 ;;
*"--binary-mode"*) echo "loaded: $(cat)" >> "` + log + `" ;;
esac
`
	for _, n := range []string{"mariadb", "mysql", "mariadb-dump", "mariadb-binlog"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(script), 0o700); err != nil { // #nosec G306 -- a test program
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() string { b, _ := os.ReadFile(log); return string(b) }
}

// The files of a restore are checked before the database is dropped: a link
// or a pipe in the backup, in the dump's place or among the binary logs, ends
// it with nothing changed. A dump and logs as every version wrote them load.
func TestRestoreChecksFilesBeforeDrop(t *testing.T) {
	ctx := context.Background()
	oldWork := WorkDir
	defer func() { WorkDir = oldWork }()
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("root only"), 0o600); err != nil {
		t.Fatal(err)
	}
	be, err := backend.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	blob, _, err := r.SaveBlob(ctx, repo.DataBlob, []byte("SELECT 'dump';"))
	if err != nil {
		t.Fatal(err)
	}
	file := func(name string) repo.Node {
		return repo.Node{Name: name, Type: repo.NodeFile, Mode: 0o600, Size: 14, Content: []repo.ID{blob}}
	}
	link := func(name string) repo.Node {
		return repo.Node{Name: name, Type: repo.NodeSymlink, Mode: uint32(0o777 | fs.ModeSymlink), LinkTarget: secret}
	}
	pipe := func(name string) repo.Node {
		return repo.Node{Name: name, Type: repo.NodeFifo, Mode: uint32(0o600 | fs.ModeNamedPipe)}
	}
	dir := func(name string, nodes ...repo.Node) repo.Node {
		id, err := r.SaveTree(ctx, &repo.Tree{Nodes: nodes})
		if err != nil {
			t.Fatal(err)
		}
		return repo.Node{Name: name, Type: repo.NodeDir, Mode: uint32(0o700 | fs.ModeDir), Subtree: &id}
	}
	snapshot := func(kind string, db repo.SQLDatabase, n repo.Node) *repo.Snapshot {
		id, err := r.SaveTree(ctx, &repo.Tree{Nodes: []repo.Node{dir("stage", n)}})
		if err != nil {
			t.Fatal(err)
		}
		return &repo.Snapshot{Tree: id, SQL: &repo.SQLBackup{Engine: "mysql", Kind: kind, Databases: []repo.SQLDatabase{db}}}
	}
	start := time.Now().Add(-time.Hour)
	full := func(n repo.Node) *repo.Snapshot {
		return snapshot("full", repo.SQLDatabase{Name: "shop", File: "/stage/shop.sql", FirstLSN: "binlog.000001:4", Start: start, Finish: start}, n)
	}
	logs := func(n repo.Node) []*repo.Snapshot {
		return []*repo.Snapshot{snapshot("log", repo.SQLDatabase{Name: Binlog, File: "/stage/binlog", FirstLSN: "binlog.000001", LastLSN: "binlog.000002",
			Start: start.Add(time.Minute), Finish: start.Add(2 * time.Minute)}, dir("binlog", file("binlog.000001"), n))}
	}
	type scenario struct {
		name string
		full *repo.Snapshot
		logs []*repo.Snapshot
		ok   bool
	}
	scenarios := []scenario{
		{"dump", full(file("shop.sql")), nil, true},
		{"dump is a link", full(link("shop.sql")), nil, false},
		{"dump is a pipe", full(pipe("shop.sql")), nil, false},
		{"dump is a folder", full(dir("shop.sql", file("x"))), nil, false},
		{"dump is not there", full(file("other.sql")), nil, false},
		{"logs", full(file("shop.sql")), logs(file("binlog.000002")), true},
		{"a log is a link", full(file("shop.sql")), logs(link("binlog.000002")), false},
		{"a log is a pipe", full(file("shop.sql")), logs(pipe("binlog.000002")), false},
		{"a log is a folder", full(file("shop.sql")), logs(dir("binlog.000002", file("x"))), false},
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			said := fakeMySQL(t)
			WorkDir = t.TempDir()
			ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			fetched := 0
			_, err := RestoreFromRepo(ctx, r, sc.full, sc.logs, RestoreOptions{Database: "shop", Replace: true, PointInTime: sc.logs != nil, Fetched: func() {
				if fetched++; strings.Contains(said(), "DROP DATABASE") {
					t.Error("the repository is free only after the database is gone")
				}
			}})
			got := said()
			if sc.ok {
				if fetched != 1 {
					t.Errorf("told %d times that everything was read", fetched)
				}
				if err != nil || !strings.Contains(got, "DROP DATABASE") || !strings.Contains(got, "loaded: SELECT 'dump';") {
					t.Errorf("%v\n%s", err, got)
				}
				if sc.logs != nil && !strings.Contains(got, "binlog.000002") {
					t.Errorf("the logs were not replayed:\n%s", got)
				}
				return
			}
			if err == nil || strings.Contains(got, "DROP DATABASE") || strings.Contains(got, "CREATE USER") {
				t.Errorf("error %v, asked of the server:\n%s", err, got)
			}
		})
	}
}

// The client never sends a file of this computer to the server, also when the
// account for a replay is made and tried.
func TestClientNeverSendsFiles(t *testing.T) {
	said := fakeMySQL(t)
	ctx := context.Background()
	s, err := Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	u, err := s.newReplayUser(ctx, "shop", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	u.drop(ctx)
	n := 0
	for _, l := range strings.Split(strings.TrimSpace(said()), "\n") {
		if strings.Contains(l, "--print-defaults") {
			continue // does not connect
		}
		n++
		if !strings.Contains(l, "--local-infile=0") || strings.Contains(l, "--defaults-file=") && strings.Index(l, " --") != strings.Index(l, " --defaults-file=") {
			t.Errorf("client run with %q", l)
		}
	}
	if n < 5 {
		t.Errorf("only %d calls:\n%s", n, said())
	}
}
