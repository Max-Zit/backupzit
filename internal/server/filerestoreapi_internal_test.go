package server

import (
	"strings"
	"testing"
)

// Paths are split by the system of the computer the backup is from, whatever
// the console runs on; what the listing shows can be sent back.
func TestAPIPath(t *testing.T) {
	for _, c := range []struct {
		path    string
		windows bool
		want    string // "!" refused
	}{
		{`C:\Users\bob\f.txt`, true, "C|Users|bob|f.txt"},
		{`c:/Users/bob`, true, "C|Users|bob"},
		{`\\nas01\data\x`, true, "UNC|nas01|data|x"},
		{`\`, true, ""},
		{`C:\`, true, "C"},
		{`C:\a\..\b`, true, "!"},
		{"/srv/a", false, "srv|a"},
		{`/srv/a\b`, false, "!"},
		{`\\`, true, "UNC"},
		{"/", false, ""},
		{"", false, ""},
		{"/srv/../etc", false, "!"},
		{"/a\x00b", false, "!"},
	} {
		got, err := apiPath(c.path, c.windows)
		if err != nil {
			if c.want != "!" {
				t.Errorf("%q: %v", c.path, err)
			}
			continue
		}
		if strings.Join(got, "|") != c.want {
			t.Errorf("%q: %q, want %q", c.path, got, c.want)
		}
		again, err := apiPath(agentSyntaxPath(got, c.windows), c.windows)
		if err != nil || strings.Join(again, "|") != c.want {
			t.Errorf("%q: the listed path gives %q %v", c.path, again, err)
		}
	}
}
