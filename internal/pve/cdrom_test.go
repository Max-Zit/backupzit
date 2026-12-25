package pve

import "testing"

func TestCDROMVolume(t *testing.T) {
	for v, want := range map[string]bool{"none": true, "cdrom": true, "local:iso/debian.iso": true, "file=nas:iso/x.iso": true, "/dev/sr0": true,
		"local-lvm:vm-105-disk-0": false, "local:105/vm-105-disk-0.qcow2": false, "nas:import/x.ova": false, "local:iso/../images/105/d.raw": false, "": false} {
		if got := cdromVolume(v); got != want {
			t.Errorf("%q: %v", v, got)
		}
	}
}
