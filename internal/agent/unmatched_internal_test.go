package agent

import "testing"

// 0.70 review L6: a source that matched nothing makes the run a warning,
// except {users} alone (a server may have no user folders).
func TestUnmatchedWarns(t *testing.T) {
	for _, c := range []struct {
		in   []string
		want bool
	}{
		{nil, false},
		{[]string{`{users}\Documents`}, false},
		{[]string{`E:\Shares\*`}, true},
		{[]string{`{users}\Documents`, `/data/*/exports`}, true},
	} {
		if got := unmatchedWarns(c.in); got != c.want {
			t.Errorf("unmatchedWarns(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}
