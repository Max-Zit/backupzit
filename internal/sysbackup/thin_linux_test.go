package sysbackup

import "testing"

// lsblk of a machine with its root on a thin volume: the volume is listed
// below both hidden parts of its pool.
func TestMountedBelowThinPool(t *testing.T) {
	devs, err := parseLsblk([]byte(`{"blockdevices":[{"name":"sda","path":"/dev/sda","type":"disk","children":[
		{"name":"sda2","path":"/dev/sda2","type":"part","fstype":"LVM2_member","children":[
			{"name":"vg-pool_tmeta","path":"/dev/mapper/vg-pool_tmeta","type":"lvm","children":[{"name":"vg-pool-tpool","path":"/dev/mapper/vg-pool-tpool","type":"lvm","children":[
				{"name":"vg-root","path":"/dev/mapper/vg-root","type":"lvm","fstype":"xfs","mountpoints":["/"]}]}]},
			{"name":"vg-pool_tdata","path":"/dev/mapper/vg-pool_tdata","type":"lvm","children":[{"name":"vg-pool-tpool","path":"/dev/mapper/vg-pool-tpool","type":"lvm","children":[
				{"name":"vg-root","path":"/dev/mapper/vg-root","type":"lvm","fstype":"xfs","mountpoints":["/"]}]}]},
			{"name":"vg-home","path":"/dev/mapper/vg-home","type":"lvm","fstype":"ext4","mountpoints":["/home"]}]}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, lv := range devs[0].Children[0].Children {
		for _, d := range mountedBelow(lv) {
			if d.Name != "vg-root" {
				t.Errorf("found %s", d.Name)
			}
			n++
		}
	}
	if n == 0 {
		t.Error("the root on the thin volume was not found")
	}
}
