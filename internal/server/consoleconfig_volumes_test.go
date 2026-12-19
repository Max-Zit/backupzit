package server

import (
	"context"
	"io/fs"
	"net/http/httptest"
	"path"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/vmfs"
)

// treeFS is a guest file system with the given files that lists its
// folders (guestFS lists nothing).
type treeFS struct{ guestFS }

func (g treeFS) List(dir string) ([]vmfs.Entry, error) {
	dir = vmfs.Clean(dir)
	seen := map[string]bool{}
	var out []vmfs.Entry
	for f := range g.guestFS {
		rest, ok := strings.CutPrefix(f, strings.TrimSuffix(dir, "/")+"/")
		if !ok {
			continue
		}
		name, _, more := strings.Cut(rest, "/")
		if !seen[name] {
			seen[name] = true
			out = append(out, vmfs.Entry{Name: name, Path: path.Join(dir, name), IsDir: more})
		}
	}
	if len(out) == 0 {
		if _, err := g.Stat(dir); err != nil {
			return nil, fs.ErrNotExist
		}
	}
	return out, nil
}

// 0.78 S2: the Docker / Podman deployment keeps the console's data folder
// in a named volume (<project>_data) and its database in <project>_db; the
// secrets there are admin-only like in /var/lib/backupzit, the database
// volume on the console's host only.
func TestConsoleSecretsInDockerVolumes(t *testing.T) {
	split := func(p string) []string { return strings.Split(strings.Trim(p, "/"), "/") }
	for p, want := range map[string]bool{
		"/var/lib/docker/volumes/backupzit_data/_data/secrets.key":                              true,
		"/var/lib/docker/volumes/backupzit_data/_data/key.pem":                                  true,
		"/var/lib/docker/volumes/x_data/_data/web/le.pem":                                       true,
		"/var/lib/docker/volumes/x_data/_data/web/acme-account.key":                             true,
		"/var/lib/docker/volumes/x_data/_data/initial-admin-password.txt":                       true,
		"/var/lib/containers/storage/volumes/bz_data/_data/secrets.key":                         true,
		"/home/ana/.local/share/containers/storage/volumes/bz_data/_data/secrets.key":           true,
		"/lxc/105/rootfs/var/lib/docker/volumes/bz_data/_data/secrets.key":                      true,
		"/var/lib/docker/volumes/x_data/_data/dist/backupzit-agent.msi":                         false,
		"/var/lib/docker/volumes/x_data/_data/audit-head.json":                                  false,
		"/var/lib/docker/volumes/x_data/secrets.key":                                            false,
		"/var/lib/docker/volumes/pg/_data/pgdata/PG_VERSION":                                    false,
		"/var/lib/docker/volumes/backupzit_db/_data/PG_VERSION":                                 false, // console host only
		"/home/ana/.local/share/containers/storage/volumes/bz_data/_data/web/acme-account.json": false,
		"/srv/var/lib/docker/volumes/backupzit_data/_data/secrets.key":                          false,
	} {
		if got := isConsoleConfigPath(split(p)); got != want {
			t.Errorf("isConsoleConfigPath(%s) = %v", p, got)
		}
	}
	for p, want := range map[string]bool{
		"/var/lib/docker/volumes/backupzit_db/_data":                               true,
		"/var/lib/docker/volumes/backupzit_db/_data/base/1/2":                      true,
		"/var/lib/containers/storage/volumes/bz_db/_data/PG_VERSION":               true,
		"/home/ana/.local/share/containers/storage/volumes/bz_db/_data/PG_VERSION": true,
		"/var/lib/docker/volumes/backupzit_data/_data/secrets.key":                 true,
		"/var/lib/docker/volumes/backupzit_dbx/_data/PG_VERSION":                   false,
		"/var/lib/docker/volumes/mysql/_data/ibdata1":                              false,
	} {
		if got := consoleHostSecrets.isPath(split(p)); got != want {
			t.Errorf("console host: isPath(%s) = %v", p, got)
		}
	}
	for p, want := range map[string]bool{
		"/var/lib/docker": true, "/var/lib/docker/volumes": true, "/var/lib/docker/volumes/x_data/_data/web": true,
		"/home/ana/.local": true, "/var/lib/docker/image": false, "/home/ana/Documents": false,
	} {
		if got := holdsConsoleConfig(split(p)); got != want {
			t.Errorf("holdsConsoleConfig(%q) = %v", p, got)
		}
	}
	// A backup the console cannot read: sources of the homes alone do not
	// count (rootless Podman is rare), ~/.local and Docker's volumes do.
	for _, c := range []struct {
		sources []string
		want    bool
	}{
		{[]string{"/home"}, false},
		{[]string{"/home/ana"}, false},
		{[]string{"/home/ana/.local/share"}, true},
		{[]string{"/var/lib/docker/volumes"}, true},
		{[]string{"/var/lib/docker/volumes/backupzit_data/_data/secrets.key"}, true},
	} {
		if got := sourcesMayHoldConsoleConfig(c.sources); got != c.want {
			t.Errorf("sourcesMayHoldConsoleConfig(%q) = %v", c.sources, got)
		}
	}
	req := httptest.NewRequest("POST", "/", nil)
	req = req.WithContext(context.WithValue(req.Context(), userCtxKey, &User{Username: "restore", Role: "restore"}))
	s := &Server{}
	for _, c := range []struct {
		sources  []string
		includes []string
		want     error
	}{
		{[]string{"/home"}, []string{"/home/ana"}, nil},
		{[]string{"/var/lib/docker"}, []string{"/var/lib/docker/volumes/backupzit_data/_data/secrets.key"}, errConsoleConfig},
		{[]string{"/var/lib/docker"}, []string{"/var/lib/docker/volumes"}, errConsoleConfigFolder},
	} {
		run := Run{Kind: api.KindBackup, SnapshotID: "abc", Paths: c.sources}
		if got := s.checkConsoleConfigRestore(req, run, c.includes); got != c.want {
			t.Errorf("unreadable backup of %q, restore %q: %v, want %v", c.sources, c.includes, got, c.want)
		}
	}

	// Guest disks: a Docker host without the console keeps its database
	// volumes and folders free; the console's Docker host does not.
	other := treeFS{guestFS{
		"/var/lib/docker/volumes/app_db/_data/PG_VERSION": true,
		"/var/lib/docker/volumes/web/_data/index.html":    true,
		"/home/ana/notes.txt":                             true,
	}}
	console := treeFS{guestFS{
		"/var/lib/docker/volumes/backupzit_db/_data/PG_VERSION":  true,
		"/var/lib/docker/volumes/backupzit_data/_data/key.pem":   true,
		"/var/lib/docker/volumes/backupzit_data/_data/audit.log": true,
	}}
	rootless := treeFS{guestFS{
		"/home/bob/.local/share/containers/storage/volumes/bz_data/_data/secrets.key": true,
	}}
	for _, c := range []struct {
		f    vmfs.FS
		sel  string
		want bool
	}{
		{other, "/var/lib/docker", false},
		{other, "/var/lib/docker/volumes/app_db/_data/PG_VERSION", false},
		{other, "/", false},
		{console, "/var/lib/docker/volumes/backupzit_data/_data/key.pem", true},
		{console, "/var/lib/docker/volumes/backupzit_data/_data/audit.log", false},
		{console, "/var/lib/docker", true},
		{console, "/var/lib/docker/volumes/backupzit_db/_data/PG_VERSION", true},
		{rootless, "/home", true},
		{rootless, "/home/bob/.local/share/containers/storage/volumes/bz_data/_data/secrets.key", true},
	} {
		if got := vmConsoleConfigRestoreRefused(c.f, c.sel); got != c.want {
			t.Errorf("guest %v, %s: refused %v", c.f, c.sel, got)
		}
	}
	if guestConsoleSecrets(other).isVolumePath("/var/lib/docker/volumes/app_db/_data/PG_VERSION") ||
		!guestConsoleSecrets(console).isVolumePath("/var/lib/docker/volumes/backupzit_db/_data/PG_VERSION") {
		t.Error("guest download check of the database volume")
	}
}

// fsHolds resolves a pattern in the middle of a secret path by listing,
// never takes a listed name for a pattern again (a folder named "*"), and
// keeps the folder rule of a pattern at the end.
func TestFSHolds(t *testing.T) {
	files := map[string]bool{"/v/*/_data/x": true, "/v/a/_data/web/k.pem": true}
	stat := func(p string) bool {
		for f := range files {
			if f == p || strings.HasPrefix(f, p+"/") {
				return true
			}
		}
		return false
	}
	list := func(dir string) []string {
		switch dir {
		case "/v":
			return []string{"*", "a"}
		}
		return nil
	}
	for _, c := range []struct {
		want []string
		ok   bool
	}{
		{[]string{"v", "*", "_data", "x"}, true},
		{[]string{"v", "*", "_data", "web", "*.pem"}, true},
		{[]string{"v", "*", "_data", "y"}, false},
		{[]string{"v", "b*", "_data", "x"}, false},
	} {
		if got := fsHolds(stat, list, c.want); got != c.ok {
			t.Errorf("fsHolds(%q) = %v", c.want, got)
		}
	}
	if fsHolds(stat, nil, []string{"v", "*", "_data", "x"}) {
		t.Error("without a listing a pattern in the middle holds nothing")
	}
}
