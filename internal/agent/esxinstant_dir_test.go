package agent

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// S19: the instant VMs of ESXi live in the agent's own folder; one of the
// folder before 0.71 is used only while VMs run from it and the folder is
// the agent user's own, and a configuration whose Dir is not a plain name
// is ignored.
func TestESXiInstantFolder(t *testing.T) {
	oldNew, oldBefore := esxiInstantDir, esxiInstantDirBefore
	t.Cleanup(func() { esxiInstantDir, esxiInstantDirBefore = oldNew, oldBefore })
	esxiInstantDir = filepath.Join(t.TempDir(), "instant-esxi")
	esxiInstantDirBefore = filepath.Join(t.TempDir(), "old-instant-esxi")

	if esxiBase() != esxiInstantDir {
		t.Fatalf("base %s without an old folder", esxiBase())
	}
	if err := saveESXiInstant(esxiInstant{Dir: "web1-instant", Name: "web1"}); err != nil {
		t.Fatal(err)
	}
	// Planted configurations with a path or a dot folder in Dir.
	for i, d := range []string{"../../../tmp/x", ".", "..", "", "a/b"} {
		b := []byte(`{"dir":"` + d + `","name":"planted"}`)
		if err := os.WriteFile(filepath.Join(esxiInstantDir, "vms", "x"+string(rune('0'+i))+".json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got := loadESXiInstants()
	if len(got) != 1 || got[0].Dir != "web1-instant" {
		t.Errorf("loaded %+v, want only web1-instant", got)
	}

	if runtime.GOOS == "windows" {
		return // the old folder is a Linux path
	}
	if err := os.MkdirAll(filepath.Join(esxiInstantDirBefore, "vms"), 0o700); err != nil {
		t.Fatal(err)
	}
	if esxiBase() != esxiInstantDir {
		t.Error("an old folder without VMs is used")
	}
	if err := os.WriteFile(filepath.Join(esxiInstantDirBefore, "vms", "old.json"), []byte(`{"dir":"old","name":"old"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if esxiBase() != esxiInstantDirBefore {
		t.Error("VMs running from the old folder are not served from it")
	}
	if err := os.Chmod(esxiInstantDirBefore, 0o777); err != nil {
		t.Fatal(err)
	}
	if esxiBase() != esxiInstantDir {
		t.Error("an old folder others may write to is used")
	}
}

// 0.72 review R1-9: removing the last VM of the folder before 0.71 removes
// its overlay and export there, although removing its configuration makes
// the new folder the current one.
func TestESXiInstantRemoveOldFolder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the old folder is a Linux path")
	}
	oldNew, oldBefore := esxiInstantDir, esxiInstantDirBefore
	t.Cleanup(func() { esxiInstantDir, esxiInstantDirBefore = oldNew, oldBefore })
	esxiInstantDir = filepath.Join(t.TempDir(), "instant-esxi")
	esxiInstantDirBefore = filepath.Join(t.TempDir(), "old-instant-esxi")
	for _, d := range []string{"vms/old", "export/old"} {
		if err := os.MkdirAll(filepath.Join(esxiInstantDirBefore, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(esxiInstantDirBefore, "vms", "old.json"), []byte(`{"dir":"old","name":"old"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got := loadESXiInstants()
	if len(got) != 1 {
		t.Fatalf("loaded %+v", got)
	}
	removeESXiInstant(got[0])
	for _, d := range []string{"vms/old", "export/old", "vms/old.json"} {
		if _, err := os.Stat(filepath.Join(esxiInstantDirBefore, d)); !os.IsNotExist(err) {
			t.Errorf("%s left behind in the old folder", d)
		}
	}
}

func TestValidInstantDir(t *testing.T) {
	for d, want := range map[string]bool{"web1-instant": true, "vm": true, "vm_2": true, "a..b": true, "": false, ".": false, "..": false, "../x": false, "a/b": false, `a\b`: false, ".hidden": false, "a b": false} {
		if validInstantDir(d) != want {
			t.Errorf("%q: %v", d, !want)
		}
	}
}

// Two ESXi instant starts of the same name never share an export folder:
// each gets a folder it created itself.
func TestNewExportDirExclusive(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "export")
	var got []string
	for i := 0; i < 3; i++ {
		d, err := newExportDir(parent, "web-instant")
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, d)
	}
	if got[0] != "web-instant" || got[1] != "web-instant_2" || got[2] != "web-instant_3" {
		t.Fatalf("folders %v", got)
	}
	for _, d := range got {
		if fi, err := os.Stat(filepath.Join(parent, d)); err != nil || !fi.IsDir() {
			t.Fatalf("%s not created: %v", d, err)
		}
	}
}
