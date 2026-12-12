package server

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/imaging"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/vmfs"
)

// guestFS is a guest file system with the given files (no links).
type guestFS map[string]bool

func (g guestFS) List(string) ([]vmfs.Entry, error) { return nil, nil }
func (g guestFS) Stat(p string) (vmfs.Entry, error) {
	p = vmfs.Clean(p)
	for f := range g {
		if f == p || strings.HasPrefix(f, p+"/") || p == "/" {
			return vmfs.Entry{Path: p, IsDir: f != p}, nil
		}
	}
	return vmfs.Entry{}, fs.ErrNotExist
}
func (g guestFS) ReadFile(string) (io.Reader, int64, error) { return nil, 0, errors.New("no") }

// A file restore from a guest disk of the console host: the restore
// operator gets neither server.env nor a folder above it, while the guest
// holds it; an administrator does.
func TestVMConsoleConfigRestore(t *testing.T) {
	req := func(role string) *http.Request {
		r := httptest.NewRequest("POST", "/", nil)
		return r.WithContext(context.WithValue(r.Context(), userCtxKey, &User{Username: role, Role: role}))
	}
	console := guestFS{"/etc/backupzit/server.env": true, "/etc/hosts": true}
	other := guestFS{"/etc/hosts": true}
	for _, c := range []struct {
		f    vmfs.FS
		sel  string
		role string
		want error
	}{
		{console, "/etc/backupzit/server.env", "restore", errConsoleConfig},
		{console, "/etc", "restore", errConsoleConfigFolder},
		{console, "/", "operator", errConsoleConfigFolder},
		{console, "/etc/hosts", "restore", nil},
		{other, "/etc", "restore", nil},
		{console, "/etc", "admin", nil},
		{console, "/etc/backupzit/server.env", "admin", nil},
	} {
		if got := vmConsoleConfigRestore(req(c.role), c.f, c.sel); got != c.want {
			t.Errorf("%s by %s: %v, want %v", c.sel, c.role, got, c.want)
		}
	}
}

func TestConsoleConfigPaths(t *testing.T) {
	split := func(p string) []string { return strings.Split(strings.Trim(p, "/"), "/") }
	for p, want := range map[string]bool{
		"/etc/backupzit/server.env": true, "/ETC/BackupZit/Server.env": true, "/etc/x/../backupzit/server.env": true,
		"/etc/backupzit/agent.json": false, "/srv/etc/backupzit/server.env": false, "/etc/backupzit": false,
	} {
		if got := isConsoleConfigPath(split(p)); got != want {
			t.Errorf("isConsoleConfigPath(%s) = %v", p, got)
		}
		if got := isConsoleConfigVolumePath(p); got != want {
			t.Errorf("isConsoleConfigVolumePath(%s) = %v", p, got)
		}
	}
	for p, want := range map[string]bool{
		"": true, "/etc": true, "/etc/backupzit": true, "/etc/srv/..": true,
		"/etc/backupzit/server.env": false, "/etc/ssh": false, "/srv": false,
	} {
		comps := split(p)
		if p == "" {
			comps = nil
		}
		if got := holdsConsoleConfig(comps); got != want {
			t.Errorf("holdsConsoleConfig(%q) = %v", p, got)
		}
	}
	for _, c := range []struct {
		sources []string
		want    bool
	}{
		{nil, true},
		{[]string{"/"}, true},
		{[]string{"/etc"}, true},
		{[]string{"/etc/backupzit/server.env"}, true},
		{[]string{"/e*"}, true},
		{[]string{"/etc/*/server.env"}, true},
		{[]string{"{users}/Documents"}, false},
		{[]string{"/srv/www", "/home"}, false},
		{[]string{"/srv/*/etc"}, false},
		{[]string{`C:\Data`, `D:\`}, false},
	} {
		if got := sourcesMayHoldConsoleConfig(c.sources); got != c.want {
			t.Errorf("sourcesMayHoldConsoleConfig(%q) = %v", c.sources, got)
		}
	}
}

// 0.75 review S2: the console's secrets are its data folder's keys, the
// embedded database and the initial password besides server.env, also in
// a container's file volume (lxc/<ID>/<volume>/...).
func TestConsoleSecretPaths(t *testing.T) {
	split := func(p string) []string { return strings.Split(strings.Trim(p, "/"), "/") }
	for p, want := range map[string]bool{
		"/var/lib/backupzit/secrets.key":                      true,
		"/var/lib/backupzit/key.pem":                          true,
		"/var/lib/backupzit/web/key.pem":                      true,
		"/var/lib/backupzit/web/Other.PEM":                    true,
		"/var/lib/backupzit/web/acme-account.key":             true,
		"/var/lib/backupzit/pgdata":                           true,
		"/var/lib/backupzit/pgdata/base/1/2":                  true,
		"/var/lib/backupzit/initial-admin-password.txt":       true,
		"/lxc/105/rootfs/etc/backupzit/server.env":            true,
		"/LXC/105/mp0/var/lib/backupzit/secrets.key":          true,
		"/var/lib/backupzit/dist/backupzit-agent.msi":         false,
		"/var/lib/backupzit/cert.pem":                         false,
		"/var/lib/backupzit/web":                              false,
		"/var/lib/backupzit":                                  false,
		"/lxc/105/etc/backupzit/server.env":                   false,
		"/srv/105/rootfs/etc/backupzit/server.env":            false,
		"/lxc/105/rootfs/var/lib/backupzit/audit-head.json":   false,
		"/lxc/105/rootfs/var/lib/backupzit/web/acme-acc.json": false,
	} {
		if got := isConsoleConfigPath(split(p)); got != want {
			t.Errorf("isConsoleConfigPath(%s) = %v", p, got)
		}
	}
	for p, want := range map[string]bool{
		"/var": true, "/var/lib/backupzit": true, "/var/lib/backupzit/web": true,
		"/lxc": true, "/lxc/105": true, "/lxc/105/rootfs": true, "/lxc/105/rootfs/etc": true,
		"/var/lib/backupzit/dist": false, "/var/log": false, "/lxc/105/rootfs/srv": false,
	} {
		if got := holdsConsoleConfig(split(p)); got != want {
			t.Errorf("holdsConsoleConfig(%q) = %v", p, got)
		}
	}
	req := func(role string) *http.Request {
		r := httptest.NewRequest("POST", "/", nil)
		return r.WithContext(context.WithValue(r.Context(), userCtxKey, &User{Username: role, Role: role}))
	}
	console := guestFS{"/var/lib/backupzit/web/key.pem": true}
	if got := vmConsoleConfigRestore(req("restore"), console, "/var/lib"); got != errConsoleConfigFolder {
		t.Errorf("folder above the certificate keys: %v", got)
	}
	if got := vmConsoleConfigRestore(req("restore"), console, "/var/lib/backupzit/pgdata/PG_VERSION"); got != errConsoleConfig {
		t.Errorf("file in pgdata: %v", got)
	}
}

// imageVol is a disk image volume with the given paths (backslashes).
type imageVol map[string]bool

func (v imageVol) Stat(p string) (imaging.Entry, error) {
	if v[p] {
		return imaging.Entry{Path: p}, nil
	}
	return imaging.Entry{}, fs.ErrNotExist
}

// 0.75 review S2: downloads and restores from a disk image apply the
// console-secrets rule like the file browser.
func TestImageConsoleConfigRestore(t *testing.T) {
	req := func(role string) *http.Request {
		r := httptest.NewRequest("POST", "/", nil)
		return r.WithContext(context.WithValue(r.Context(), userCtxKey, &User{Username: role, Role: role}))
	}
	holding := imageVol{`\etc\backupzit\server.env`: true}
	empty := imageVol{}
	for _, c := range []struct {
		paths []string
		role  string
		vol   volumeStatter
		want  error
	}{
		{[]string{`\etc\backupzit\server.env`}, "restore", empty, errConsoleConfig},
		{[]string{`\Var\Lib\BackupZit\secrets.key`}, "restore", empty, errConsoleConfig},
		{[]string{`\etc`}, "restore", holding, errConsoleConfigFolder},
		{[]string{`\`}, "operator", holding, errConsoleConfigFolder},
		{[]string{`\etc`}, "restore", empty, nil},
		{[]string{`\etc`}, "restore", nil, errConsoleConfigFolder}, // volume not readable
		{[]string{`\Users\bob`}, "restore", holding, nil},
		{[]string{`\etc\backupzit\server.env`}, "admin", holding, nil},
		{[]string{`\`}, "admin", holding, nil},
	} {
		got := imageConsoleConfigRestore(req(c.role), c.paths, func() bool { return volumeHoldsConsoleConfig(c.vol) })
		if got != c.want {
			t.Errorf("%q by %s: %v, want %v", c.paths, c.role, got, c.want)
		}
	}
}

// 0.75 review S2: a restore of a folder above a container volume is
// refused for the other roles when a container holds the console's
// secrets; the snapshot is read for them below lxc/<ID>/<volume>.
func TestConsoleConfigInContainerSnapshot(t *testing.T) {
	ctx := context.Background()
	be, err := backend.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be, repo.Password("pw"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	dir := func(name string, nodes ...repo.Node) repo.Node {
		tr := &repo.Tree{Nodes: nodes}
		tr.Sort()
		id, err := r.SaveTree(ctx, tr)
		if err != nil {
			t.Fatal(err)
		}
		return repo.Node{Name: name, Type: repo.NodeDir, Subtree: &id}
	}
	file := func(name string) repo.Node { return repo.Node{Name: name, Type: repo.NodeFile} }
	root := func(n repo.Node) repo.ID { return *dir("", n).Subtree }
	holding := root(dir("lxc", dir("105", dir("rootfs", dir("var", dir("lib", dir("BackupZit", dir("pgdata", file("PG_VERSION")))))))))
	other := root(dir("lxc", dir("105", dir("rootfs", dir("etc", file("hosts")), dir("var", dir("lib", dir("backupzit", file("audit-head.json"))))))))
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if !consoleConfigInSnapshot(ctx, r, holding) {
		t.Error("the container's pgdata was not found")
	}
	if consoleConfigInSnapshot(ctx, r, other) {
		t.Error("a container without the console's secrets counts as holding them")
	}
}
