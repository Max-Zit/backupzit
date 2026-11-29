// Package uilangtest checks the texts of a recovery program against its
// uilang.Catalog. It is for tests only.
package uilangtest

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/uilang"
)

// CheckCatalog checks the texts of the program in dir against its
// catalog: every language has every text, with the format verbs of the
// English one, the same spaces and line breaks at the ends, and no entries
// for texts the program no longer has. German is checked against English
// too. Fewer than minTexts texts mean the parser looked at the wrong
// files.
func CheckCatalog(t testing.TB, dir string, catalog uilang.Catalog, minTexts int) {
	t.Helper()
	texts := Texts(t, dir)
	if len(texts) < minTexts {
		t.Fatalf("only %d texts found; is the parser looking at the right files?", len(texts))
	}
	used := map[string]bool{}
	for _, p := range texts {
		used[p.EN] = true
		if msg := Compare(p.EN, p.DE); msg != "" {
			t.Errorf("%s: German %s: %q", p.Pos, msg, p.DE)
		}
	}
	for l := range catalog {
		if !slices.Contains(uilang.Languages, l) || l == "de" || l == "en" {
			t.Errorf("translations for %q: not a language of the program, or written in the code", l)
		}
	}
	for _, l := range uilang.Languages {
		if l == "de" || l == "en" {
			continue
		}
		m := catalog[l]
		var missing []string
		for en := range used {
			s, ok := m[en]
			switch {
			case !ok || s == "":
				missing = append(missing, strconv.Quote(en))
			default:
				if msg := Compare(en, s); msg != "" {
					t.Errorf("%s: %s for %q: %q", l, msg, en, s)
				}
			}
		}
		slices.Sort(missing)
		for _, en := range missing {
			t.Errorf("%s: no translation for %s", l, en)
		}
		for en := range m {
			if !used[en] {
				t.Errorf("%s: translation of %q, a text the program no longer has", l, en)
			}
		}
	}
}

// Compare says what is wrong with a translation s of the English
// text en, or "" when it fits: the same format verbs for the same
// arguments, the same spaces and line breaks at both ends, the same number
// of lines, and a format that fmt can fill without complaint.
func Compare(en, s string) string {
	if a, b := verbs(en), verbs(s); !slices.Equal(a, b) {
		return fmt.Sprintf("format verbs %v, English has %v", b, a)
	}
	const ws = " \r\n"
	if lead := func(x string) string { return x[:len(x)-len(strings.TrimLeft(x, ws))] }; lead(en) != lead(s) {
		return "other spaces or line breaks at the start"
	}
	if trail := func(x string) string { return x[len(strings.TrimRight(x, ws)):] }; trail(en) != trail(s) {
		return "other spaces or line breaks at the end"
	}
	if strings.Count(en, "\n") != strings.Count(s, "\n") {
		return "another number of lines"
	}
	if vs := verbs(en); len(vs) > 0 {
		args := make([]any, len(vs))
		for _, v := range vs {
			n, _ := strconv.Atoi(v[:strings.IndexByte(v, ':')])
			if v[len(v)-1] == 'd' {
				args[n-1] = 1
			} else {
				args[n-1] = "x"
			}
		}
		if out := fmt.Sprintf(s, args...); strings.Contains(out, "%!") {
			return "a format fmt cannot fill: " + out
		}
	}
	return ""
}

// verbs lists the format verbs of s as "argument:verb", sorted, so a
// translation that names its arguments (%[2]s) where the sentence needs
// another order compares equal to the English.
func verbs(s string) []string {
	const flags = "+-# 0123456789."
	var out []string
	arg := 0
	for i := 0; i < len(s); i++ {
		if s[i] != '%' {
			continue
		}
		i++
		if i < len(s) && s[i] == '%' {
			continue
		}
		for i < len(s) && strings.IndexByte(flags, s[i]) >= 0 {
			i++
		}
		if i < len(s) && s[i] == '[' {
			end := strings.IndexByte(s[i:], ']')
			if end < 0 {
				return append(out, "bad argument index")
			}
			n, err := strconv.Atoi(s[i+1 : i+end])
			if err != nil || n < 1 {
				return append(out, "bad argument index")
			}
			arg = n - 1
			i += end + 1
			for i < len(s) && strings.IndexByte(flags, s[i]) >= 0 {
				i++
			}
		}
		if i >= len(s) {
			return append(out, "% at the end")
		}
		out = append(out, fmt.Sprintf("%d:%c", arg+1, s[i]))
		arg++
	}
	slices.Sort(out)
	return out
}

// Pair is a text of a program as written in the code: German and
// English, and where it is.
type Pair struct{ DE, EN, Pos string }

// Texts returns every text of the program in dir: the literals passed to
// t and tf, and the entries of [][2]string tables (German, English) that
// are passed to t by index, in all source files of every platform.
func Texts(tb testing.TB, dir string) []Pair {
	tb.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		tb.Fatal(err)
	}
	fset := token.NewFileSet()
	var out []Pair
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			tb.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.FuncDecl:
				// t and tf themselves pass their arguments on.
				return n.Name.Name != "t" && n.Name.Name != "tf"
			case *ast.CompositeLit:
				if types.ExprString(n.Type) != "[][2]string" {
					return true
				}
				for _, e := range n.Elts {
					el, ok := e.(*ast.CompositeLit)
					if !ok || len(el.Elts) != 2 {
						tb.Errorf("%s: a text table entry must be {German, English}", fset.Position(e.Pos()))
						continue
					}
					de, ok1 := stringValue(el.Elts[0])
					en, ok2 := stringValue(el.Elts[1])
					if !ok1 || !ok2 {
						tb.Errorf("%s: a text table entry must be two string literals", fset.Position(e.Pos()))
						continue
					}
					out = append(out, Pair{de, en, fset.Position(e.Pos()).String()})
				}
			case *ast.CallExpr:
				id, ok := n.Fun.(*ast.Ident)
				if !ok || (id.Name != "t" && id.Name != "tf") || len(n.Args) < 2 {
					return true
				}
				de, ok1 := stringValue(n.Args[0])
				en, ok2 := stringValue(n.Args[1])
				if ok1 && ok2 {
					out = append(out, Pair{de, en, fset.Position(n.Pos()).String()})
					return true
				}
				// A lookup in a text table (collected above) is fine; any
				// other expression could not be checked.
				_, idx1 := n.Args[0].(*ast.IndexExpr)
				_, idx2 := n.Args[1].(*ast.IndexExpr)
				if !idx1 || !idx2 {
					tb.Errorf("%s: %s needs string literals (or a [][2]string table) so its translations can be checked", fset.Position(n.Pos()), id.Name)
				}
			}
			return true
		})
	}
	return out
}

// stringValue is the value of a string literal or of a sum of them.
func stringValue(e ast.Expr) (string, bool) {
	switch e := e.(type) {
	case *ast.BasicLit:
		if e.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(e.Value)
		return s, err == nil
	case *ast.BinaryExpr:
		if e.Op != token.ADD {
			return "", false
		}
		a, ok1 := stringValue(e.X)
		b, ok2 := stringValue(e.Y)
		return a + b, ok1 && ok2
	case *ast.ParenExpr:
		return stringValue(e.X)
	}
	return "", false
}
