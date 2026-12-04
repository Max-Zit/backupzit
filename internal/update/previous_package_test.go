package update

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestKeepPreviousPackageRepacksInstalledDeb(t *testing.T) {
	root, work := t.TempDir(), t.TempDir()
	bin := filepath.Join(root, "usr", "bin", "backupzit-server")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("console"), 0o755); err != nil {
		t.Fatal(err)
	}
	conf := filepath.Join(root, "etc", "backupzit")
	if err := os.MkdirAll(conf, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(conf, "server.env"), []byte("BACKUPZIT_DB=x\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	status := "Package: backupzit-server\nStatus: install ok installed\nVersion: 0.67.2\n" +
		"Architecture: amd64\nMaintainer: BackupZit <support@backupzit.example>\n" +
		"Description: test\n backupzit\nConffiles:\n /etc/backupzit/server.env abc\n"
	entries := "/usr/bin/backupzit-server\n/etc/backupzit/server.env\n"
	a := &Applier{
		Root: root, Work: work, Binary: bin, CurrentVersion: "0.67.2", OSFamily: "deb",
		Run: func(_ context.Context, name string, args ...string) ([]byte, error) {
			switch {
			case name == "dpkg-query" && len(args) > 0 && args[0] == "-W":
				return []byte("backupzit-server\t0.67.2\tamd64"), nil
			case name == "dpkg-query" && len(args) > 0 && args[0] == "-s":
				return []byte(status), nil
			case name == "dpkg-query" && len(args) > 0 && args[0] == "-L":
				return []byte(entries), nil
			case name == "dpkg-deb":
				return nil, os.WriteFile(args[len(args)-1], []byte("fake package"), 0o644)
			}
			return nil, nil
		},
	}
	pkg, err := a.keepPreviousPackage(context.Background())
	if err != nil || pkg == "" {
		t.Fatalf("keepPreviousPackage: %q %v", pkg, err)
	}
	if filepath.Base(pkg) != "backupzit-server_0.67.2_amd64.deb" {
		t.Errorf("package name %q", pkg)
	}
	ctl, err := os.ReadFile(filepath.Join(work, "previous-package", "DEBIAN", "control"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(ctl), "Status:") || strings.Contains(string(ctl), "Conffiles:") {
		t.Errorf("installed-state lines in control:\n%s", ctl)
	}
	if !strings.Contains(string(ctl), "Package: backupzit-server") || !strings.Contains(string(ctl), "Version: 0.67.2") {
		t.Errorf("control incomplete:\n%s", ctl)
	}
	for _, rel := range []string{"usr/bin/backupzit-server", "etc/backupzit/server.env"} {
		if _, err := os.Stat(filepath.Join(work, "previous-package", rel)); err != nil {
			t.Errorf("%s not repacked: %v", rel, err)
		}
	}
}

func TestInstallPackageCommands(t *testing.T) {
	var calls []string
	a := &Applier{
		Run: func(_ context.Context, name string, args ...string) ([]byte, error) {
			calls = append(calls, name+" "+strings.Join(args, " "))
			return nil, nil
		},
	}
	if err := a.installPackage(context.Background(), "deb", "/tmp/x.deb"); err != nil {
		t.Fatal(err)
	}
	if err := a.installPackage(context.Background(), "rpm", "/tmp/x.rpm"); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(calls, "\n")
	if !strings.Contains(joined, "dpkg -i /tmp/x.deb") || !strings.Contains(joined, "rpm -U --replacepkgs /tmp/x.rpm") {
		t.Errorf("commands:\n%s", joined)
	}
}
