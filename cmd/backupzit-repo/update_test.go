package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEstablishedOn(t *testing.T) {
	const port = 8500 // 0x2134
	for line, want := range map[string]bool{
		"   0: 0100007F:2134 0100007F:D2F0 01 00000000:00000000 00:00000000 00000000   998 0 1": true,
		"   0: 00000000:2134 00000000:0000 0A 00000000:00000000 00:00000000 00000000   998 0 1": false, // listening
		"   0: 0100007F:D2F0 0100007F:2134 01 00000000:00000000 00:00000000 00000000   998 0 1": false, // our own client side
		"   0: 00000000000000000000000000000000:2134 0000:1 01":                                 true,
		"  sl  local_address rem_address   st tx_queue":                                         false,
		"": false,
	} {
		if got := establishedOn(line, port); got != want {
			t.Errorf("%q: %v", line, got)
		}
	}
}

func TestLocalAddr(t *testing.T) {
	for in, want := range map[string]string{":8500": "127.0.0.1:8500", "0.0.0.0:9000": "127.0.0.1:9000", "[::]:8500": "127.0.0.1:8500",
		"10.0.0.5:8500": "10.0.0.5:8500", "vault:8500": "vault:8500"} {
		if got := localAddr(in); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
}

// The commands an administrator types use the storage directory of the
// service; what is set in the environment wins.
func TestLoadEnv(t *testing.T) {
	p := filepath.Join(t.TempDir(), "repo.env")
	if err := os.WriteFile(p, []byte("# x\nBACKUPZIT_REPO_DATA=/data/vault\nBACKUPZIT_REPO_LISTEN=\":9500\"\n#BACKUPZIT_REPO_TLS_HOSTS=a\nPATH=/evil\nBACKUPZIT_REPO_CONFIG=/x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"BACKUPZIT_REPO_DATA", "BACKUPZIT_REPO_LISTEN", "BACKUPZIT_REPO_TLS_HOSTS"} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
	t.Setenv("BACKUPZIT_REPO_CONFIG", "/mine")
	path := os.Getenv("PATH")
	loadEnv(p)
	for k, want := range map[string]string{"BACKUPZIT_REPO_DATA": "/data/vault", "BACKUPZIT_REPO_LISTEN": ":9500", "BACKUPZIT_REPO_TLS_HOSTS": "",
		"BACKUPZIT_REPO_CONFIG": "/mine", "PATH": path} {
		if got := os.Getenv(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	loadEnv(filepath.Join(t.TempDir(), "missing"))
}

func TestInstallCommandKeepsConfiguration(t *testing.T) {
	if got := strings.Join(installCommand("deb", "/x/a.deb"), " "); got != "dpkg --force-confold -i /x/a.deb" {
		t.Error(got)
	}
	// rpm -U refuses an older package and keeps %config(noreplace).
	if got := strings.Join(installCommand("rpm", "/x/a.rpm"), " "); got != "rpm -U /x/a.rpm" {
		t.Error(got)
	}
}
