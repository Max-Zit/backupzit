package mysqldb

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// #145: "database.table" patterns with * and ?, everything else literal.
func TestNoDataPatterns(t *testing.T) {
	for _, c := range []struct {
		p  string
		ok bool
	}{
		{"shop.sessions", true}, {"*.cache_*", true}, {"wp?.wp_options", true}, {"a.b.c", true},
		{"sessions", false}, {".sessions", false}, {"shop.", false}, {"", false}, {" shop.x", false},
		{"shop.x\n", false}, {"shop.x\x00", false}, {"shop." + strings.Repeat("x", 200), false},
	} {
		if err := CheckNoDataPattern(c.p); (err == nil) != c.ok {
			t.Errorf("%q: %v", c.p, err)
		}
	}
	for _, c := range []struct {
		p, n string
		ok   bool
	}{
		{"*", "", true}, {"*", "abc", true}, {"a*", "abc", true}, {"a*c", "abbbc", true}, {"a*c", "abcd", false},
		{"?", "a", true}, {"?", "", false}, {"a?c", "abc", true}, {"a?c", "ac", false},
		{"cache_*", "cache_form", true}, {"cache_*", "Cache_form", false}, {"*_log", "access_log", true},
		{"a[b]", "a[b]", true}, {"a[b]", "ab", false}, {`a\*`, `a\x`, true}, {"*a*b*", "xaybz", true}, {"*a*b", "xaybz", false},
		{"ä?", "äö", true},
	} {
		if got := globMatch(c.p, c.n); got != c.ok {
			t.Errorf("globMatch(%q, %q) = %v", c.p, c.n, got)
		}
	}
}

// The patterns expand per database; each pattern that matched is marked,
// views are not offered (only base tables are listed).
func TestNoDataExpansion(t *testing.T) {
	pats := []string{"shop.sessions", "*.cache_*", "hr.nothing", "sho?.log"}
	used := make([]bool, len(pats))
	got := noDataFor(pats, "shop", []string{"orders", "sessions", "cache_page", "cache_form", "log", "logs"}, used)
	if want := []string{"cache_form", "cache_page", "log", "sessions"}; !slices.Equal(got, want) {
		t.Errorf("shop: %v, want %v", got, want)
	}
	got = noDataFor(pats, "blog", []string{"posts", "cache_x"}, used)
	if want := []string{"cache_x"}; !slices.Equal(got, want) {
		t.Errorf("blog: %v", got)
	}
	if !slices.Equal(used, []bool{true, true, false, true}) {
		t.Errorf("used %v", used)
	}
	if !mentionsDB(pats, "hr") || !mentionsDB(pats, "anything") || mentionsDB([]string{"shop.x"}, "Shop") {
		t.Error("mentionsDB")
	}
}

// The dump arguments: every name is one argument after "--" or inside its
// own --ignore-table=, so a table named like an option or with shell
// characters is never an option or a command.
func TestNoDataDumpArgs(t *testing.T) {
	evil := []string{"--result-file=/etc/passwd", "x; rm -rf /", "a b"}
	args := dataDumpArgs("shop", evil, true, false, false)
	i := slices.Index(args, "--")
	if i < 0 || i != len(args)-2 || args[i+1] != "shop" {
		t.Fatalf("data args %q", args)
	}
	for _, tb := range evil {
		if !slices.Contains(args[:i], "--ignore-table=shop."+tb) {
			t.Errorf("no --ignore-table for %q: %q", tb, args)
		}
	}
	if !slices.Contains(args, "--source-data=2") || slices.Contains(args, "--master-data=2") {
		t.Errorf("binary log position option: %q", args)
	}
	if a := dataDumpArgs("shop", nil, true, false, true); !slices.Contains(a, "--master-data=2") {
		t.Errorf("old MySQL: %q", a)
	}
	if a := dataDumpArgs("shop", nil, true, true, false); !slices.Contains(a, "--master-data=2") {
		t.Errorf("MariaDB: %q", a)
	}
	if a := dataDumpArgs("shop", nil, false, false, false); slices.ContainsFunc(a, func(s string) bool { return strings.Contains(s, "-data=") || strings.HasPrefix(s, "--ignore-table") }) {
		t.Errorf("without binary log: %q", a)
	}

	args = schemaDumpArgs("shop", evil)
	i = slices.Index(args, "--")
	if i < 0 || !slices.Equal(args[i+1:], append([]string{"shop"}, evil...)) {
		t.Fatalf("schema args %q", args)
	}
	for _, want := range []string{"--no-data", "--triggers", "--skip-routines", "--skip-events", "--single-transaction"} {
		if !slices.Contains(args[:i], want) {
			t.Errorf("schema args without %s: %q", want, args)
		}
	}
}

func TestUnescapeBatch(t *testing.T) {
	for in, want := range map[string]string{`plain`: "plain", `a\tb`: "a\tb", `a\nb`: "a\nb", `a\\b`: `a\b`, `a\0`: "a\x00", `end\`: `end\`} {
		if got := unescapeBatch(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	if got := sqlString(`it's \ ok`); got != `'it''s \\ ok'` {
		t.Errorf("sqlString: %s", got)
	}
}

// D5: database names that the batch output escapes (backslash, tab,
// newline) come back as their real names, and their dumps get file names
// of their own.
func TestParseDatabasesUnescapes(t *testing.T) {
	got := parseDatabases("shop\na\\\\b\ntab\\there\nline\\nbreak\nmysql\nsys\r\n")
	want := []string{"shop", `a\b`, "tab\there", "line\nbreak"}
	if len(got) != len(want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
	used := map[string]bool{}
	a, b, c := dumpFile("/s", "a/b", used), dumpFile("/s", `a\b`, used), dumpFile("/s", "a_b", used)
	if a == b || b == c || a == c {
		t.Fatalf("dump files collide: %s %s %s", a, b, c)
	}
	if filepath.Base(a) != "a_b.sql" {
		t.Errorf("first file %s, want a_b.sql", a)
	}
}
