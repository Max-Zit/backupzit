package main

import (
	"bufio"
	"os"
	"strings"
)

// envFile is the configuration of the service. systemd reads it for "serve";
// the commands an administrator types read it themselves, so that "status"
// or "undelete" work on the storage directory the service uses.
const envFile = "/etc/backupzit-repo/repo.env"

// loadEnv sets the BACKUPZIT_REPO_ variables of file p that are not in the
// environment yet. Without the file, or without the right to read it, the
// defaults stay.
func loadEnv(p string) {
	f, err := os.Open(p) // #nosec G304 -- the service's configuration file
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
		if !ok || !strings.HasPrefix(k, "BACKUPZIT_REPO_") {
			continue
		}
		if v = strings.TrimSpace(v); len(v) > 1 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		if _, set := os.LookupEnv(k); !set {
			_ = os.Setenv(k, v)
		}
	}
}
