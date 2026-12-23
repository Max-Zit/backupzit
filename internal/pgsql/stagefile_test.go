package pgsql

import "testing"

func TestStageFile(t *testing.T) {
	used := map[string]bool{}
	for _, c := range [][2]string{{"a/b", "a_b.dump"}, {"a_b", "a_b-2.dump"}, {`a\b`, "a_b-3.dump"}, {"A_b", "A_b.dump"}} {
		if got := stageFile(c[0], used); got != c[1] {
			t.Errorf("%s: %s, want %s", c[0], got, c[1])
		}
	}
}
