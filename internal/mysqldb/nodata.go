package mysqldb

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode"

	"github.com/max-zit/backupzit/internal/repo"
)

// Tables without their data (#145): a job can name tables whose rows are
// not backed up, only their structure and triggers (sessions, caches, log
// tables). Each is a "database.table" pattern in which * stands for any
// run of characters and ? for one; everything else is literal and matched
// exactly (table names on Linux are case-sensitive). The database name is
// the part before the first dot. A dump then has two passes: the matching
// tables with --no-data first (views and triggers of the other tables may
// name them), then the database with --ignore-table for each of them.

// MaxNoData is the most patterns a job may have.
const MaxNoData = 100

// CheckNoDataPattern tells whether p is a valid pattern.
func CheckNoDataPattern(p string) error {
	db, table, ok := strings.Cut(p, ".")
	switch {
	case !ok || db == "" || table == "":
		return fmt.Errorf("%q: write a table as database.table, e.g. shop.sessions or *.cache_*", p)
	case len(p) > 200:
		return fmt.Errorf("%q: at most 200 characters", p)
	case strings.ContainsFunc(p, unicode.IsControl), strings.TrimSpace(p) != p:
		return fmt.Errorf("%q: no spaces at the ends and no control characters", p)
	}
	return nil
}

// globMatch matches name against a pattern with * (any run of characters,
// also none) and ? (one character); everything else is literal.
func globMatch(pattern, name string) bool {
	p, n := []rune(pattern), []rune(name)
	pi, ni := 0, 0
	star, mark := -1, 0
	for ni < len(n) {
		switch {
		case pi < len(p) && (p[pi] == '?' || p[pi] == n[ni]) && p[pi] != '*':
			pi++
			ni++
		case pi < len(p) && p[pi] == '*':
			star, mark = pi, ni
			pi++
		case star >= 0:
			pi = star + 1
			mark++
			ni = mark
		default:
			return false
		}
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}

// noDataFor returns the tables of database db that patterns leave without
// data (sorted), and marks in used the patterns that matched one.
func noDataFor(patterns []string, db string, tables []string, used []bool) []string {
	var out []string
	for _, t := range tables {
		for i, p := range patterns {
			pdb, pt, _ := strings.Cut(p, ".")
			if globMatch(pdb, db) && globMatch(pt, t) {
				used[i] = true
				out = append(out, t)
				break
			}
		}
	}
	sort.Strings(out)
	return out
}

// mentionsDB tells whether a pattern can match a table of db (so its
// tables need to be listed).
func mentionsDB(patterns []string, db string) bool {
	for _, p := range patterns {
		if pdb, _, _ := strings.Cut(p, "."); globMatch(pdb, db) {
			return true
		}
	}
	return false
}

// dataDumpArgs are the mysqldump arguments of a database with its data,
// without the tables in skip. Every name is a separate argument (no shell).
func dataDumpArgs(db string, skip []string, logBin, mariaDB, oldSourceData bool) []string {
	args := []string{"--single-transaction", "--routines", "--events", "--triggers", "--hex-blob", "--default-character-set=utf8mb4"}
	if logBin {
		if mariaDB || oldSourceData {
			args = append(args, "--master-data=2")
		} else {
			args = append(args, "--source-data=2")
		}
	}
	for _, t := range skip {
		args = append(args, "--ignore-table="+db+"."+t)
	}
	return append(args, "--", db)
}

// schemaDumpArgs are the mysqldump arguments of tables of db without
// their rows: structure and triggers only (routines and events come with
// the data pass).
func schemaDumpArgs(db string, tables []string) []string {
	args := []string{"--single-transaction", "--no-data", "--triggers", "--skip-routines", "--skip-events", "--default-character-set=utf8mb4", "--", db}
	return append(args, tables...)
}

// baseTables lists the tables of db (not views or sequences).
func (s *Server) baseTables(ctx context.Context, db string) ([]string, error) {
	out, err := s.queryRaw(ctx, "SELECT table_name FROM information_schema.tables WHERE table_schema = "+sqlString(db)+
		" AND table_type IN ('BASE TABLE', 'SYSTEM VERSIONED')")
	if err != nil {
		return nil, err
	}
	var tables []string
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSuffix(l, "\r"); l != "" {
			tables = append(tables, unescapeBatch(l))
		}
	}
	return tables, nil
}

// sqlString quotes s as an SQL string literal.
func sqlString(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, "'", "''").Replace(s) + "'"
}

// unescapeBatch undoes the escapes of the client's batch output (-B):
// \t, \n, \0 and \\ in values.
func unescapeBatch(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 == len(s) {
			b.WriteByte(s[i])
			continue
		}
		i++
		switch s[i] {
		case 't':
			b.WriteByte('\t')
		case 'n':
			b.WriteByte('\n')
		case '0':
			b.WriteByte(0)
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// errNoDataWithLogs refuses tables without data in a job with binary log
// backups: replaying the logs into the empty tables would fail.
var errNoDataWithLogs = errors.New("tables without data cannot be combined with binary log backups (point-in-time restores would replay changes into empty tables); turn the log backups off or remove the tables without data")

// DataExcluded returns the tables of database name in a full backup whose
// rows were left out (schema only).
func DataExcluded(sn *repo.Snapshot, name string) []string {
	if d := find(sn, name); d != nil {
		return d.DataExcluded
	}
	return nil
}
