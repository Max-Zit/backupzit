package update

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// signedPackage writes a package of version (kind, format) into dir and
// returns its signed release list and entry.
func signedPackage(t *testing.T, key ed25519.PrivateKey, dir, version, kind, format string) ([]byte, string, File, string) {
	t.Helper()
	data := []byte("package " + kind + " " + version)
	sum := sha256.Sum256(data)
	f := File{Name: "backupzit-" + kind + "_" + version + "_amd64." + format, Kind: kind, Format: format, Arch: "amd64", Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:])}
	raw, _ := json.Marshal(Manifest{Product: "backupzit", Version: version, Files: []File{f}})
	p := filepath.Join(dir, f.Name)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return raw, Sign(raw, key), f, p
}

// #133: one package is kept, the one of the last successful update; it is
// used only if its release list verifies and it is the package of the
// version asked for, of the right kind and format, unchanged.
func TestKeptPackage(t *testing.T) {
	r := newRelease(t, "0.1.0")
	src, kept := t.TempDir(), filepath.Join(t.TempDir(), "last-good")
	raw, sig, f, pkg := signedPackage(t, r.key, src, "0.72.0", "server", "deb")
	if err := KeepPackage(kept, raw, sig, f, pkg); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(pkg); err == nil {
		t.Error("the package was copied, not moved")
	}
	p, got, err := KeptPackage(kept, r.keys, "0.72.0", []string{"server"}, "deb")
	if err != nil || got.Name != f.Name || p != filepath.Join(kept, f.Name) {
		t.Fatalf("kept: %q %+v %v", p, got, err)
	}
	for what, c := range map[string]struct {
		keys          []string
		version, kind string
		format        string
	}{
		"other version":  {r.keys, "0.71.0", "server", "deb"},
		"other kind":     {r.keys, "0.72.0", "agent", "deb"},
		"other format":   {r.keys, "0.72.0", "server", "rpm"},
		"untrusted keys": {newRelease(t, "0.1.0").keys, "0.72.0", "server", "deb"},
	} {
		if _, _, err := KeptPackage(kept, c.keys, c.version, []string{c.kind}, c.format); err == nil {
			t.Errorf("%s accepted", what)
		}
	}
	// Changed after it was kept.
	if err := os.WriteFile(p, []byte("evil"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := KeptPackage(kept, r.keys, "0.72.0", []string{"server"}, "deb"); err == nil {
		t.Error("a changed package was accepted")
	}

	// The next update replaces it: only one package stays.
	raw, sig, f2, pkg := signedPackage(t, r.key, src, "0.73.0", "server", "deb")
	if err := KeepPackage(kept, raw, sig, f2, pkg); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(kept)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, []string{f2.Name, keptInfo}) {
		t.Errorf("kept folder holds %v", names)
	}
	if _, _, err := KeptPackage(kept, r.keys, "0.73.0", []string{"server"}, "deb"); err != nil {
		t.Errorf("newest kept package: %v", err)
	}
	if _, _, err := KeptPackage(filepath.Join(t.TempDir(), "none"), r.keys, "0.73.0", []string{"server"}, "deb"); err == nil || !strings.Contains(err.Error(), "no package") {
		t.Errorf("nothing kept: %v", err)
	}
	if fi, err := os.Stat(kept); err != nil || (runtime.GOOS != "windows" && fi.Mode().Perm() != 0o700) {
		t.Errorf("kept folder: %v %v", fi, err)
	}
	for _, name := range []string{keptInfo, "../x.deb", ""} {
		if err := KeepPackage(kept, raw, sig, File{Name: name}, pkg); err == nil {
			t.Errorf("package named %q kept", name)
		}
	}
}

func TestReinstallCommand(t *testing.T) {
	if got := strings.Join(ReinstallCommand("deb", "/k/a.deb"), " "); got != "dpkg -i /k/a.deb" {
		t.Errorf("deb: %s", got)
	}
	if got := strings.Join(ReinstallCommand("rpm", "/k/a.rpm"), " "); got != "rpm -U --oldpackage --replacepkgs /k/a.rpm" {
		t.Errorf("rpm: %s", got)
	}
}

// #133: a successful update keeps its package; a rollback of the next one
// installs it again (checked again) before the database comes back, and
// says so; without a kept package it says what to do by hand.
func TestApplyRollbackReinstallsKeptPackage(t *testing.T) {
	ctx := context.Background()
	var up atomic.Bool
	up.Store(true)
	r := newRelease(t, "0.28.0")
	a, _ := setupApply(t, r, &up)
	if res, err := a.Apply(ctx); err != nil || res.Status != "installed" {
		t.Fatalf("%+v %v", res, err)
	}
	if _, _, err := KeptPackage(a.keptDir(), r.keys, "0.28.0", []string{"server"}, "deb"); err != nil {
		t.Fatalf("the installed package was not kept: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(a.Work, "*.deb")); len(left) > 0 {
		t.Errorf("packages left in the work folder: %v", left)
	}

	// The next update (0.29.0) fails: 0.28.0's package is installed again.
	up.Store(false)
	next := &release{key: r.key, keys: r.keys}
	next.raw, next.sig, _, _ = signedPackage(t, r.key, t.TempDir(), "0.29.0", "server", "deb")
	var m Manifest
	_ = json.Unmarshal(next.raw, &m)
	next.name = m.Files[0].Name
	next.pkg = []byte("package server 0.29.0")
	b, calls := setupApply(t, next, &up)
	b.Work, b.CurrentVersion = a.Work, "0.28.0"
	res, _ := b.Apply(ctx)
	if res.Status != "rolled-back" || !strings.Contains(res.Message, "installed again") {
		t.Fatalf("%+v", res)
	}
	reinstall := "dpkg -i " + filepath.Join(a.keptDir(), r.name)
	i, j := slices.Index(*calls, reinstall), slices.IndexFunc(*calls, func(c string) bool { return strings.HasPrefix(c, "pg_restore") })
	stop := slices.Index(*calls, "systemctl stop backupzit-server")
	if i < 0 || stop < 0 || j < 0 || !(stop < i && i < j) {
		t.Errorf("rollback commands (want stop, reinstall, pg_restore):\n%s", strings.Join(*calls, "\n"))
	}
	if got, _ := os.ReadFile(b.Binary); string(got) != "old program" {
		t.Errorf("program not restored: %q", got)
	}

	// Kept package changed meanwhile: not installed, and the result says so.
	_ = os.WriteFile(filepath.Join(a.keptDir(), r.name), []byte("evil"), 0o600)
	c, calls := setupApply(t, next, &up)
	c.Work, c.CurrentVersion = a.Work, "0.28.0"
	res, _ = c.Apply(ctx)
	if res.Status != "rolled-back" || !strings.Contains(res.Message, "by hand") || slices.Contains(*calls, reinstall) {
		t.Errorf("changed kept package: %+v\n%s", res, strings.Join(*calls, "\n"))
	}
}
