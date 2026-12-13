package restorer

import (
	"strings"
	"testing"
)

// The names of a Linux backup that Windows cannot hold (#180).
func TestWinNameProblem(t *testing.T) {
	tests := []struct {
		name string
		bad  bool
	}{
		{"libtheoraenc1:amd64.shlibs", true},
		{"a*b", true},
		{"what?", true},
		{`say"hi"`, true},
		{"<tag>", true},
		{"a>b", true},
		{"pipe|line", true},
		{"tab\there", true},
		{"bell\x07", true},
		{"trailing.", true},
		{"trailing ", true},
		{"CON", true},
		{"con", true},
		{"nul.txt", true},
		{"Aux.tar.gz", true},
		{"PRN .log", true},
		{"COM1", true},
		{"lpt9.x", true},
		{"COM¹", true},
		{"COM0", false},
		{"COM10", false},
		{"CONSOLE", false},
		{"nullable.txt", false},
		{"LPT", false},
		{".bashrc", false},
		{"..data", false},
		{"systemd\\x2dcryptsetup", false}, // a backslash is validName's
		{"Mail", false},
		{"файл.txt", false},
		{"a b.c", false},
	}
	for _, tt := range tests {
		if got := winNameProblem(tt.name) != ""; got != tt.bad {
			t.Errorf("winNameProblem(%q) = %q, want bad=%v", tt.name, winNameProblem(tt.name), tt.bad)
		}
	}
}

// A safe name is allowed on Windows and differs per original name.
func TestSafeName(t *testing.T) {
	a, b := safeName("a:b"), safeName("a:c")
	if a == b {
		t.Fatalf("same safe name %q for two names", a)
	}
	for _, s := range []string{a, b, safeName("CON"), safeName("x.")} {
		if why := winNameProblem(s); why != "" || !validName(s) || strings.ContainsAny(s, `\/`) {
			t.Errorf("safe name %q not allowed: %s", s, why)
		}
	}
}
