package restorer

import "testing"

// samePath with folding (Windows): a name the folder holds exactly picks
// only itself, other names still match in any case (#166).
func TestSamePathFold(t *testing.T) {
	names := map[string]bool{"Mail": true, "mail": true, "maildirmake.dovecot": true, "Users": true}
	tests := []struct {
		comps, inc []string
		fold       bool
		want       bool
	}{
		{[]string{"usr", "bin", "Mail"}, []string{"usr", "bin", "maildirmake.dovecot"}, true, false},
		{[]string{"usr", "bin", "Mail"}, []string{"usr", "bin", "mail"}, true, false},
		{[]string{"usr", "bin", "mail"}, []string{"usr", "bin", "mail"}, true, true},
		{[]string{"usr", "bin", "Mail"}, []string{"usr", "bin", "MAIL"}, true, true}, // not in the folder exactly: folds
		{[]string{"C", "Users"}, []string{"c", "users", "a"}, true, true},            // ancestor, folded
		{[]string{"C", "Users", "a", "x"}, []string{"c", "users", "a"}, true, true},  // below, folded
		{[]string{"usr", "bin", "Mail"}, []string{"usr", "bin", "MAIL"}, false, false},
		{[]string{"usr", "bin", "mail"}, []string{"usr", "bin", "mail"}, false, true},
	}
	for _, tc := range tests {
		if got := samePath(tc.comps, tc.inc, names, tc.fold); got != tc.want {
			t.Errorf("samePath(%q, %q, fold %v) = %v, want %v", tc.comps, tc.inc, tc.fold, got, tc.want)
		}
	}
}
