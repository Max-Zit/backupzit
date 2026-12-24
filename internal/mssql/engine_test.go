package mssql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
)

// A MySQL or PostgreSQL backup with a database of the same name is not a
// SQL Server backup.
func TestFindDBChecksEngine(t *testing.T) {
	for engine, want := range map[string]bool{"": true, "mssql": true, "mysql": false, "postgres": false} {
		sn := &repo.Snapshot{SQL: &repo.SQLBackup{Engine: engine, Kind: "full", Databases: []repo.SQLDatabase{{Name: "shop"}}}}
		if got := findDB(sn, "Shop") != nil; got != want {
			t.Errorf("engine %q: found = %v, want %v", engine, got, want)
		}
	}
}

// failingDB is a server that cannot answer queries; it records statements.
type failingDB struct{ execs *[]string }

func (d failingDB) Connect(context.Context) (driver.Conn, error) { return d, nil }
func (d failingDB) Driver() driver.Driver                        { return nil }
func (d failingDB) Prepare(string) (driver.Stmt, error)          { return nil, errors.New("not used") }
func (d failingDB) Close() error                                 { return nil }
func (d failingDB) Begin() (driver.Tx, error)                    { return nil, errors.New("not used") }
func (d failingDB) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return nil, errors.New("query failed")
}
func (d failingDB) ExecContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Result, error) {
	*d.execs = append(*d.execs, q)
	return driver.ResultNoRows, nil
}

// Whether the target database exists must be known before a restore without
// "replace".
func TestRestoreNeedsToKnowTheTarget(t *testing.T) {
	var execs []string
	s := &Server{db: sql.OpenDB(failingDB{&execs})}
	defer s.Close()
	err := s.Restore(context.Background(), RestoreOptions{Target: "shop", Full: "x.bak"})
	if err == nil || !strings.Contains(err.Error(), "look for the database shop") || len(execs) != 0 {
		t.Errorf("restore: %v, statements %q", err, execs)
	}
}
