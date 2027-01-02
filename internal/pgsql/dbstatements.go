package pgsql

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// A pg_dump in the custom format always holds how to create its database:
// encoding, sort order, owner, rights and settings. pg_restore leaves them out
// unless it creates the database itself, under the original name. Here they are
// taken out of it for the name the database is restored under (0.89): without
// them a replaced database belonged to postgres, and everybody could connect.

// dbEntry finds the lines of `pg_restore --list` about the database itself.
var dbEntry = regexp.MustCompile(`^\d+; \d+ \d+ (DATABASE|DATABASE PROPERTIES|(ACL|COMMENT) - DATABASE) `)

// databaseStatements are the statement that creates the database target like the
// one in dump ("" unknown) and those that set its owner, rights and settings.
// It fails when this pg_restore cannot read the dump.
func (s *Server) databaseStatements(ctx context.Context, dump, target string) (create string, settings []string, err error) {
	out, err := asPostgres(ctx, s.bin("pg_restore"), "--list", "--create", dump) // without --create they are not listed
	if err != nil {
		return "", nil, fmt.Errorf("the dump cannot be read with the pg_restore of this server: %w", err)
	}
	var lines []string
	for _, l := range strings.Split(string(out), "\n") {
		if dbEntry.MatchString(l) {
			lines = append(lines, l)
		}
	}
	if len(lines) == 0 {
		return "", nil, nil
	}
	list := filepath.Join(filepath.Dir(dump), "database.list")
	if err := writeNew(list, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		return "", nil, err
	}
	if err := givePostgres(list); err != nil {
		return "", nil, err
	}
	args := []string{"--create", "--use-list=" + list}
	if major, _ := strconv.Atoi(strings.SplitN(s.Version, ".", 2)[0]); major == 0 || major >= 12 {
		args = append(args, "--file=-") // before 12 a file of that name
	}
	out, err = asPostgres(ctx, s.bin("pg_restore"), append(args, dump)...)
	if err != nil {
		return "", nil, fmt.Errorf("read the settings of the database from the dump: %w", err)
	}
	create, settings = parseDatabaseSQL(string(out), target)
	return create, settings, nil
}

// parseDatabaseSQL takes the statements about the database out of a script of
// pg_restore and puts target in the place of its name. Values in them come from
// whoever owned the database and may hold anything, also line ends and
// semicolons, so the script is split by its quotes, and only the kinds of
// statements expected are taken.
func parseDatabaseSQL(sql, target string) (create string, settings []string) {
	std := false
	for _, toks := range sqlStatements(sql) {
		words := strings.Join(firstWords(toks, 3), " ")
		if strings.HasPrefix(words, "SET standard_conforming_strings") {
			std = len(toks) > 0 && strings.EqualFold(toks[len(toks)-1], "on")
			continue
		}
		if !std { // backslashes could end a string elsewhere than it is read here
			continue
		}
		at := -1 // the name follows DATABASE
		for i, t := range toks {
			if t == "DATABASE" {
				at = i + 1
				break
			}
		}
		if at < 1 || at >= len(toks) {
			continue
		}
		switch first, before := toks[0], ""; {
		case first == "CREATE" && at == 2:
			create = withName(toks, at, target)
			continue
		case first == "ALTER" && at == 2:
		case first == "GRANT" || first == "REVOKE" || first == "COMMENT":
			if before = toks[at-2]; before != "ON" {
				continue
			}
		case first == "ALTER" && toks[1] == "ROLE":
			if before = toks[at-2]; before != "IN" {
				continue
			}
		default:
			continue
		}
		settings = append(settings, withName(toks, at, target))
	}
	return create, settings
}

func withName(toks []string, at int, name string) string {
	out := append([]string(nil), toks...)
	out[at] = quoteIdent(name)
	return strings.Join(out, " ")
}

func firstWords(toks []string, n int) []string { return toks[:min(n, len(toks))] }

// sqlStatements splits a script into statements and these into tokens: quoted
// names and strings as they are, words, and single other characters. Comments
// and commands of psql (lines that start with a backslash) are left out. An
// unfinished statement at the end is dropped.
func sqlStatements(sql string) (out [][]string) {
	var cur []string
	lineStart := true
	for i := 0; i < len(sql); {
		c := sql[i]
		rest := sql[i:]
		switch {
		case lineStart && c == '\\' || strings.HasPrefix(rest, "--"):
			n := strings.IndexByte(rest, '\n')
			if n < 0 {
				n = len(rest)
			}
			i += n
			continue
		case c == '\n':
			lineStart = true
			i++
			continue
		case c == ' ' || c == '\t' || c == '\r':
			i++
			continue
		case c == '\'' || c == '"':
			j := i + 1
			for j < len(sql) {
				if sql[j] != c {
					j++
				} else if j+1 < len(sql) && sql[j+1] == c {
					j += 2 // a doubled quote
				} else {
					break
				}
			}
			if j >= len(sql) {
				return out
			}
			cur = append(cur, sql[i:j+1])
			i = j + 1
		case c == ';':
			if len(cur) > 0 {
				out = append(out, cur)
			}
			cur = nil
			i++
		case wordByte(c):
			j := i
			for j < len(sql) && wordByte(sql[j]) {
				j++
			}
			cur = append(cur, sql[i:j])
			i = j
		default:
			cur = append(cur, string(c))
			i++
		}
		lineStart = false
	}
	return out
}

func wordByte(c byte) bool {
	return c == '_' || c == '$' || c == '-' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}
