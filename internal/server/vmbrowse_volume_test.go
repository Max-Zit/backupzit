package server

import (
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/vmfs"
)

// B10 (round 4): switching the disk sent the partition of the previous
// disk along ("no volume p3"). The browse page falls back to the first
// browsable partition when the one asked for is not on this disk.
func TestHasVolume(t *testing.T) {
	vols := []vmfs.Volume{{ID: "p1"}, {ID: "p2"}}
	if !hasVolume(vols, "p2") {
		t.Error("p2 is on the disk")
	}
	if hasVolume(vols, "p3") || hasVolume(nil, "p1") {
		t.Error("p3 is not on the disk")
	}
}

// #181: a BitLocker volume is listed as BitLocker-encrypted (not "vfat")
// and the page says why its files cannot be browsed, in the user's language.
func TestVMBrowseBitLocker(t *testing.T) {
	s := &Server{}
	if err := s.loadTemplates(); err != nil {
		t.Fatal(err)
	}
	vols := []vmfs.Volume{{ID: "p1", Name: "Partition 1", FS: "vfat"}, {ID: "p3", Name: "Partition 3", FS: "bitlocker"}}
	for _, tc := range []struct {
		lang, label, note string
		err               string
	}{
		{"en", "BitLocker-encrypted", "files cannot be browsed", ""},
		{"de", "BitLocker-verschlüsselt", "Dateien können nicht durchsucht werden", ""},
		{"en", "BitLocker-encrypted", "", "an error shown instead"},
	} {
		tpl, ok := s.page(tc.lang, "vmbrowse")
		if !ok {
			t.Fatal("no vmbrowse page")
		}
		data := map[string]any{"Run": Run{ID: 1}, "VMID": 100, "Disk": "scsi0", "Disks": []string{"scsi0"}, "Volumes": vols,
			"Volume": vmfs.Volume{}, "BitLocker": true, "Path": "/"}
		var b strings.Builder
		if err := tpl.ExecuteTemplate(&b, "content", pageData{Data: data, Error: tc.err}); err != nil {
			t.Fatal(err)
		}
		got := b.String()
		if !strings.Contains(got, ", "+tc.label+"</option>") {
			t.Errorf("%s: BitLocker volume not labelled: %s", tc.lang, got)
		}
		if strings.Contains(got, "bitlocker") || !strings.Contains(got, ", vfat") {
			t.Errorf("%s: file system names wrong: %s", tc.lang, got)
		}
		if tc.note != "" && !strings.Contains(got, tc.note) {
			t.Errorf("%s: no note %q", tc.lang, tc.note)
		}
		if tc.err != "" && strings.Contains(got, "files cannot be browsed") {
			t.Errorf("note shown next to an error")
		}
	}
}
