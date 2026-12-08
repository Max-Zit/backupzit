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
