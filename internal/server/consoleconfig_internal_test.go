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

	"github.com/max-zit/backupzit/internal/api"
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
	btrfs := guestFS{"/@/etc/backupzit/server.env": true, "/home/a": true}
	fedora := guestFS{"/root/etc/backupzit/server.env": true}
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
		// A btrfs disk: the system in a subvolume (0.80 S7).
		{btrfs, "/@/etc/backupzit/server.env", "restore", errConsoleConfig},
		{btrfs, "/@", "restore", errConsoleConfigFolder},
		{btrfs, "/", "restore", errConsoleConfigFolder},
		{btrfs, "/home", "restore", nil},
		{console, "/root", "restore", nil},
		{console, "/home", "restore", nil},
		{fedora, "/root/etc", "restore", errConsoleConfigFolder},
		{other, "/", "restore", nil},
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
		"/etc/backupzit/agent.json": false, "/srv/etc/backupzit/server.env": true, "/etc/backupzit": false,
		// At any depth (0.80 S7).
		"/proc/1/root/etc/backupzit/server.env": true, "/@/etc/backupzit/server.env": true, "/.snapshots/7/snapshot/etc/backupzit/server.env": true,
		"/srv/app/server.env": false,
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
		"/.snapshots": true, "/.snapshots/7/snapshot/etc": true, "/@": true, "/proc/1": true, "/root": false, "/.snapshots/7/info.xml": false,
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
		"/var/lib/backupzit/console-backup":                   true,
		"/var/lib/backupzit/console-backup/files/secrets.key": true,
		"/var/lib/backupzit-update/db-before-0.85.0-1.dump":   true,
		"/var/lib/backupzit-update":                           true,
		"/var/lib/backupzit-appliance/ready":                  false,
		"/lxc/105/rootfs/etc/backupzit/server.env":            true,
		"/LXC/105/mp0/var/lib/backupzit/secrets.key":          true,
		"/var/lib/backupzit/dist/backupzit-agent.msi":         false,
		"/var/lib/backupzit/cert.pem":                         false,
		"/var/lib/backupzit/web":                              false,
		"/var/lib/backupzit":                                  false,
		"/srv/105/rootfs/etc/backupzit/server.env":            true,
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
		got := imageConsoleConfigRestore(req(c.role), c.paths, c.vol)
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
	if !consoleConfigInSnapshot(ctx, r, holding, nil, consoleOnlySecrets) {
		t.Error("the container's pgdata was not found")
	}
	if consoleConfigInSnapshot(ctx, r, other, nil, consoleOnlySecrets) {
		t.Error("a container without the console's secrets counts as holding them")
	}
}

// 0.75 cross-review: the system PostgreSQL of the appliance and packaged
// installs is admin-only like the embedded database, but only on the
// console's host (0.76 F1): where the same guest file system or disk
// image volume holds one of the console's other secrets. Restore
// operators restore /var/lib of every other PostgreSQL server.
func TestConsoleSecretPostgreSQL(t *testing.T) {
	split := func(p string) []string { return strings.Split(strings.Trim(p, "/"), "/") }
	for p, want := range map[string]bool{
		"/var/lib/postgresql":                               true,
		"/var/lib/postgresql/17/main/global/pg_control":     true,
		"/var/lib/pgsql/data/pg_hba.conf":                   true,
		"/lxc/105/rootfs/var/lib/postgresql/17/main/base/1": true,
		"/var/lib/postgresql-backup/x":                      false,
		"/var/lib/mysql/ibdata1":                            false,
	} {
		if got := consoleHostSecrets.isPath(split(p)); got != want {
			t.Errorf("console host: isPath(%s) = %v", p, got)
		}
		if consoleOnlySecrets.isPath(split(p)) || isConsoleConfigPath(split(p)) {
			t.Errorf("%s is a secret on every host", p)
		}
	}
	// A guest disk.
	pg := guestFS{"/var/lib/postgresql/17/main/PG_VERSION": true, "/etc/hosts": true}
	consoleVM := guestFS{"/var/lib/postgresql/17/main/PG_VERSION": true, "/etc/backupzit/server.env": true}
	for _, c := range []struct {
		f    vmfs.FS
		sel  string
		want bool
	}{
		{pg, "/var/lib", false},
		{pg, "/", false},
		{pg, "/var/lib/postgresql/17/main/PG_VERSION", false},
		{consoleVM, "/var/lib", true},
		{consoleVM, "/var/lib/postgresql/17/main/PG_VERSION", true},
	} {
		if got := vmConsoleConfigRestoreRefused(c.f, c.sel); got != c.want {
			t.Errorf("guest %v, %s: refused %v", c.f, c.sel, got)
		}
	}
	if guestConsoleSecrets(pg).isVolumePath("/var/lib/postgresql/17/main/PG_VERSION") ||
		!guestConsoleSecrets(consoleVM).isVolumePath("/var/lib/postgresql/17/main/PG_VERSION") {
		t.Error("guest download check")
	}
	// A disk image volume; one the console cannot read may be the
	// console host's.
	req := httptest.NewRequest("POST", "/", nil)
	req = req.WithContext(context.WithValue(req.Context(), userCtxKey, &User{Username: "restore", Role: "restore"}))
	pgVol := imageVol{`\var\lib\postgresql`: true}
	consoleVol := imageVol{`\var\lib\postgresql`: true, `\var\lib\backupzit\secrets.key`: true}
	for _, c := range []struct {
		path string
		vol  volumeStatter
		want error
	}{
		{`\var\lib\postgresql\17\main\PG_VERSION`, pgVol, nil},
		{`\var\lib`, pgVol, nil},
		{`\var\lib\postgresql\17\main\PG_VERSION`, consoleVol, errConsoleConfig},
		{`\var\lib`, consoleVol, errConsoleConfigFolder},
		{`\var\lib\postgresql\17\main\PG_VERSION`, nil, errConsoleConfig},
	} {
		if got := imageConsoleConfigRestore(req, []string{c.path}, c.vol); got != c.want {
			t.Errorf("image %s in %v: %v, want %v", c.path, c.vol, got, c.want)
		}
	}
	// A file backup the console cannot read: refused only when its sources
	// may hold the console's files.
	s := &Server{}
	for _, c := range []struct {
		sources  []string
		includes []string
		want     error
	}{
		{[]string{"/var/lib/postgresql"}, nil, nil},
		{[]string{"/var/lib/postgresql"}, []string{"/var/lib/postgresql/17/main"}, nil},
		{[]string{"/"}, []string{"/var/lib/postgresql/17/main"}, errConsoleConfig},
		{[]string{"/var/lib"}, []string{"/var/lib/pgsql"}, errConsoleConfig},
		{[]string{"/"}, []string{"/var/lib"}, errConsoleConfigFolder},
	} {
		run := Run{Kind: api.KindBackup, SnapshotID: "abc", Paths: c.sources}
		if got := s.checkConsoleConfigRestore(req, run, c.includes); got != c.want {
			t.Errorf("unreadable backup of %q, restore %q: %v, want %v", c.sources, c.includes, got, c.want)
		}
	}
}

func vmConsoleConfigRestoreRefused(f vmfs.FS, sel string) bool {
	r := httptest.NewRequest("POST", "/", nil)
	r = r.WithContext(context.WithValue(r.Context(), userCtxKey, &User{Username: "restore", Role: "restore"}))
	return vmConsoleConfigRestore(r, f, sel) != nil
}

// 0.75 cross-review: a container volume on its own mount point holds the
// console's files from its root (mp0 at /var/lib/backupzit holds
// secrets.key as lxc/101/mp0/secrets.key). The container's configuration
// in the snapshot tells where each volume is mounted; ordinary files of
// volumes mounted elsewhere stay free.
func TestConsoleSecretsInMountedVolume(t *testing.T) {
	conf := "arch: amd64\nhostname: console\nrootfs: local-zfs:subvol-101-disk-0,size=8G\n" +
		"mp0: local-zfs:subvol-101-disk-1,mp=/var/lib/backupzit,backup=1,size=8G\n" +
		"mp1: volume=local-zfs:subvol-101-disk-2,mp=/etc,size=1G\n" +
		"mp2: local-zfs:subvol-101-disk-3,mp=/srv/certs,size=1G\n" +
		"mp3: local-zfs:subvol-101-disk-4,mp=/var/lib/postgresql/17,size=8G\n" +
		"[before-upgrade]\nmp4: local-zfs:subvol-101-disk-5,mp=/var/lib/backupzit,size=1G\n"
	sn := &repo.Snapshot{Guests: []repo.Guest{{Platform: "proxmox", Type: "lxc", VMID: 101, Config: conf, Disks: []repo.GuestDisk{
		{Key: "rootfs", Image: -1, Path: "lxc/101/rootfs"},
		{Key: "mp0", Image: -1, Path: "lxc/101/mp0"},
		{Key: "mp1", Image: -1, Path: "lxc/101/mp1"},
		{Key: "mp2", Image: -1, Path: "lxc/101/mp2"},
		{Key: "mp3", Image: -1, Path: "lxc/101/mp3"},
		{Key: "mp4", Image: -1, Path: "lxc/101/mp4"},
	}}}}
	m := snapshotMounts(sn)
	split := func(p string) []string { return strings.Split(strings.Trim(p, "/"), "/") }
	for p, want := range map[string]bool{
		"/lxc/101/mp0/secrets.key":                    true,
		"/lxc/101/mp0/web/key.pem":                    true,
		"/lxc/101/mp0/pgdata/base/1/2":                true,
		"/LXC/101/MP0/initial-admin-password.txt":     true,
		"/lxc/101/mp1/backupzit/server.env":           true,
		"/lxc/101/mp3/main/PG_VERSION":                true,
		"/lxc/101/rootfs/etc/backupzit/server.env":    true,
		"/lxc/101/mp0/dist/backupzit-agent.msi":       false,
		"/lxc/101/mp0/audit-head.json":                false,
		"/lxc/101/mp1/hosts":                          false,
		"/lxc/101/mp2/key.pem":                        false, // mounted at /srv/certs
		"/lxc/101/mp2/web/key.pem":                    false,
		"/lxc/101/mp4/secrets.key":                    false, // only in a snapshot section: not mounted
		"/lxc/101/mp0/../mp2/secrets.key":             false,
		"/lxc/101/mp2/../mp0/secrets.key":             true,
		"/lxc/102/mp0/secrets.key":                    false, // another container
		"/lxc/101/rootfs/var/lib/backupzit/audit.log": false,
	} {
		if got := m.isSecret(consoleHostSecrets, split(p)); got != want {
			t.Errorf("isSecret(%s) = %v", p, got)
		}
	}
	for p, want := range map[string]bool{
		"/lxc/101/mp0": true, "/lxc/101/mp0/web": true, "/lxc/101/mp1": true, "/lxc/101/mp3": true,
		"/lxc/101/mp0/dist": false, "/lxc/101/mp2/web": false, "/lxc/101/mp1/ssh": false,
	} {
		if got := m.holds(consoleHostSecrets, split(p)); got != want {
			t.Errorf("holds(%s) = %v", p, got)
		}
	}
	// Without the snapshot (the console cannot read it): any mount point
	// counts, for volumes other than the root file system.
	for p, want := range map[string]bool{
		"/lxc/101/mp0/secrets.key": true, "/lxc/101/mp7/web/key.pem": true, "/lxc/101/mp7/backupzit/server.env": true,
		"/lxc/101/mp7/pgdata/base": true, "/lxc/101/mp7/postgresql/17": true, "/lxc/101/mp7/web": true,
		"/lxc/101/rootfs/secrets.key": false, "/srv/secrets.key": false,
	} {
		if got := inVolumeSecret(split(p)); got != want {
			t.Errorf("inVolumeSecret(%s) = %v", p, got)
		}
	}

	// The tree: the volume mounted at /var/lib/backupzit holds the key at
	// its root; one mounted at /srv/certs with key.pem does not count.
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
	holding := root(dir("lxc", dir("101", dir("rootfs", dir("etc", file("hosts"))), dir("mp0", file("secrets.key")))))
	certs := root(dir("lxc", dir("101", dir("rootfs", dir("etc", file("hosts"))), dir("mp2", file("key.pem")))))
	pg := root(dir("lxc", dir("101", dir("mp3", dir("main", file("PG_VERSION"))))))
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if !consoleConfigInSnapshot(ctx, r, holding, m, consoleHostSecrets) {
		t.Error("secrets.key at the root of the volume mounted at /var/lib/backupzit was not found")
	}
	if consoleConfigInSnapshot(ctx, r, certs, m, consoleHostSecrets) {
		t.Error("key.pem of a volume mounted at /srv/certs counts as the console's")
	}
	if !consoleConfigInSnapshot(ctx, r, pg, m, consoleHostSecrets) {
		t.Error("a volume mounted inside /var/lib/postgresql was not found")
	}
}

// 0.76 F2: for a backup the console cannot read, a container volume
// mounted exactly at a secret folder (pgdata, the system PostgreSQL) and a
// whole volume count; a volume is never mounted at a secret file. A VM or
// container backup, whose sources are guest IDs, may hold the console.
func TestConsoleConfigUnreadableBackup(t *testing.T) {
	split := func(p string) []string { return strings.Split(strings.Trim(p, "/"), "/") }
	for p, want := range map[string]bool{
		"/lxc/101/mp7/base/1/2":           true, // mounted at /var/lib/backupzit/pgdata
		"/lxc/101/mp7/17/main/PG_VERSION": true, // mounted at /var/lib/postgresql
		"/lxc/101/mp7":                    true,
		"/lxc/101/mp7/srv/www/index.html": true, // the volume may be mounted at /var/lib/postgresql
		"/lxc/101/rootfs":                 false,
	} {
		if got := inVolumeSecret(split(p)); got != want {
			t.Errorf("inVolumeSecret(%s) = %v", p, got)
		}
	}
	req := httptest.NewRequest("POST", "/", nil)
	req = req.WithContext(context.WithValue(req.Context(), userCtxKey, &User{Username: "restore", Role: "restore"}))
	ct := Run{Kind: api.KindVMBackup, SnapshotID: "abc", Paths: []string{"101"},
		Details: []byte(`{"guests":[{"vmid":101,"type":"lxc","files":2,"path":"lxc/101"}]}`)}
	vm := Run{Kind: api.KindVMBackup, SnapshotID: "abc", Paths: []string{"100"}}
	files := Run{Kind: api.KindBackup, SnapshotID: "abc", Paths: []string{"/srv/www"}}
	s := &Server{}
	for _, c := range []struct {
		name     string
		run      Run
		includes []string
		want     error
	}{
		{"whole container backup", ct, nil, errConsoleConfigFolder},
		{"container", ct, []string{"lxc/101"}, errConsoleConfigFolder},
		{"container root file system /etc", ct, []string{"lxc/101/rootfs/etc"}, errConsoleConfigFolder},
		{"container volume", ct, []string{"lxc/101/mp0"}, errConsoleConfigFolder},
		{"container file", ct, []string{"lxc/101/rootfs/srv/www/index.html"}, nil},
		{"VM backup", vm, nil, errConsoleConfigFolder},
		{"file backup of other folders", files, nil, nil},
	} {
		if got := s.checkConsoleConfigRestore(req, c.run, c.includes); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
