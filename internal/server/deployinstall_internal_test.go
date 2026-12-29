package server

import (
	"os/exec"
	"strings"
	"testing"
)

// An older package does not replace a newer agent, for rpm as for deb; the
// same version is installed again.
func TestLinuxInstallKeepsNewerAgent(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	for _, format := range []string{"deb", "rpm"} {
		for _, x := range []struct {
			have, version string
			installs      bool
		}{
			{"backupzit-agent 0.85.0", "0.84.0", false},
			{"backupzit-agent 0.100.0", "0.99.0", false},
			{"backupzit-agent 0.84.0", "0.84.0", true},
			{"backupzit-agent 0.83.0", "0.84.0", true},
			{"backupzit-agent 0.85.0", "", true}, // a development package
			{"", "0.84.0", true},
		} {
			script := "dpkg() { echo installed; }\ndnf() { echo installed; }\nrpm() { echo installed; }\nexec 3>&1\nt=/tmp\nhave='" + x.have + "'\n" + linuxInstall(format, "p."+format, x.version)
			out, err := exec.Command(sh, "-c", script).CombinedOutput()
			if got := strings.TrimSpace(string(out)) == "installed"; err != nil || got != x.installs {
				t.Errorf("%s %q over %q: %s %v", format, x.version, x.have, out, err)
			}
		}
	}
}
