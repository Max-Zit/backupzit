package sysbackup

import "testing"

func TestSelinuxActive(t *testing.T) {
	for content, want := range map[string]bool{
		"# comment\nSELINUX=enforcing\nSELINUXTYPE=targeted\n": true,
		"SELINUX=permissive\n":                                 true,
		"SELINUX = \"Enforcing\"\n":                            true,
		"SELINUX=disabled\n":                                   false,
		"#SELINUX=enforcing\nSELINUX=disabled\n":               false,
		"SELINUXTYPE=targeted\n":                               false,
	} {
		if got := selinuxActive([]byte(content)); got != want {
			t.Errorf("%q: %v, want %v", content, got, want)
		}
	}
	if selinuxActive(nil) {
		t.Error("missing config counts as active")
	}
}
