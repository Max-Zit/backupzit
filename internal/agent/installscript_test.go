//go:build !windows && !darwin

package agent

import "testing"

// #133: a failed deb or rpm update installs the kept package of the
// running version again; without one (or of another format) the script is
// the plain installation. Paths are quoted for the shell.
func TestInstallScript(t *testing.T) {
	for _, c := range []struct{ path, fallback, want string }{
		{"/u/new.deb", "", `dpkg -i '/u/new.deb' >'/u/new.deb.log' 2>&1`},
		{"/u/new.rpm", "", `rpm -U --force '/u/new.rpm' >'/u/new.rpm.log' 2>&1`},
		{"/u/new.deb", "/u/last-good/old.rpm", `dpkg -i '/u/new.deb' >'/u/new.deb.log' 2>&1`},
		{"/u/new.deb", "/u/last-good/old.deb", `dpkg -i '/u/new.deb' >'/u/new.deb.log' 2>&1 || { echo 'the update failed; installing the previous version again' >>'/u/new.deb.log'; 'dpkg' '-i' '/u/last-good/old.deb' >>'/u/new.deb.log' 2>&1; }`},
		{"/u/new.rpm", "/u/last-good/o'ld.rpm", `rpm -U --force '/u/new.rpm' >'/u/new.rpm.log' 2>&1 || { echo 'the update failed; installing the previous version again' >>'/u/new.rpm.log'; 'rpm' '-U' '--oldpackage' '--replacepkgs' '/u/last-good/o'\''ld.rpm' >>'/u/new.rpm.log' 2>&1; }`},
	} {
		if got := installScript(c.path, c.fallback); got != c.want {
			t.Errorf("%s + %q:\n got %s\nwant %s", c.path, c.fallback, got, c.want)
		}
	}
}
