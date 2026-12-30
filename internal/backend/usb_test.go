package backend

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveUSB(t *testing.T) {
	vols := []Volume{{"System", `C:\`}, {"BZBACKUP2", filepath.FromSlash("/media/bz2")}, {"Photos", `F:\`}}
	listVolumesFn = func() ([]Volume, error) { return vols, nil }
	defer func() { listVolumesFn = listVolumes }()

	dir, loc, err := ResolveUSB("usb://bzbackup*/BackupZit/pc1_ab")
	if err != nil || dir != filepath.Join(filepath.FromSlash("/media/bz2"), "BackupZit", "pc1_ab") || loc != "usb://BZBACKUP2/BackupZit/pc1_ab" {
		t.Fatalf("resolve: %q %q %v", dir, loc, err)
	}
	if _, _, err := ResolveUSB("usb://BZBACKUP1/BackupZit/pc1_ab"); !errors.Is(err, ErrNoDisk) {
		t.Errorf("other disk: %v", err)
	}
	vols = append(vols, Volume{"BZBACKUP3", `G:\`})
	if _, _, err := ResolveUSB("usb://BZBACKUP*/x"); err == nil {
		t.Error("two matching disks accepted")
	}
	vols = []Volume{{"BZBACKUP2", ""}, {"BZBACKUP3", `G:\`}}
	if _, _, err := ResolveUSB("usb://BZBACKUP2/x"); !errors.Is(err, ErrNoDisk) || !strings.Contains(err.Error(), "image file") {
		t.Errorf("mounted image file: %v", err)
	}
	if dir, _, err := ResolveUSB("usb://BZBACKUP*/x"); err != nil || !strings.HasPrefix(dir, "G:") {
		t.Errorf("disk beside an image file: %q %v", dir, err)
	}
	if USBLabel("usb://BZBACKUP2/BackupZit/x") != "BZBACKUP2" {
		t.Error("label")
	}
}
