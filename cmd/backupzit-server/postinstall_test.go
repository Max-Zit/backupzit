package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// S21: the package's postinstall script (run as root) copies the agent
// installers into the service user's folder dist only as that user, so a
// link the service user placed there is not followed with root's rights.
func TestPostinstallCopiesDistAsServiceUser(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "packaging", "linux", "server-postinstall.sh"))
	if err != nil {
		t.Fatal(err)
	}
	copies := 0
	for _, line := range strings.Split(string(b), "\n") {
		l := strings.TrimSpace(line)
		if strings.HasPrefix(l, "#") || !strings.Contains(l, "/var/lib/backupzit/dist") {
			continue
		}
		for _, cmd := range []string{"cp ", "mv ", "install ", "ln ", "tee ", ">"} {
			if strings.Contains(l, cmd) && !strings.HasPrefix(l, "as_service ") {
				t.Errorf("writes into dist as root: %s", l)
			}
		}
		if strings.HasPrefix(l, "as_service cp ") {
			copies++
		}
	}
	if copies != 1 {
		t.Errorf("%d copies into dist as the service user, want 1", copies)
	}
}
