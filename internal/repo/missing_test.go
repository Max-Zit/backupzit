package repo

import (
	"fmt"
	"testing"
	"time"
)

// 0.82: a VM that moved to another host, or a disk that is gone, keeps its
// newest backup while the newer backups of the job lack it.
func TestRetentionKeepsWhatIsMissing(t *testing.T) {
	now := time.Now()
	mk := func(day int, guests []Guest, imgs []DiskImage, missing ...string) *Snapshot {
		return &Snapshot{ID: Hash([]byte(fmt.Sprint(day))), Time: now.AddDate(0, 0, day-20), Guests: guests, Images: imgs, Stats: SnapshotStats{Missing: missing}}
	}
	web, db := Guest{Platform: "proxmox", VMID: 101, Name: "web"}, Guest{Platform: "proxmox", VMID: 102, Name: "db"}
	c, d := DiskImage{Serial: "C"}, DiskImage{Serial: "D", Model: "HDD"}
	var vms, disks []*Snapshot
	for i := range 3 {
		vms = append(vms, mk(i, []Guest{web, db}, nil))
		disks = append(disks, mk(i, nil, []DiskImage{c, d}))
	}
	for i := 3; i < 10; i++ {
		vms = append(vms, mk(i, []Guest{web}, nil, MissingGuest(102)))
		disks = append(disks, mk(i, nil, []DiskImage{c}))
	}
	disks[3].Stats.Missing = []string{MissingDisk(d)} // said once, by the first backup without it
	for name, sns := range map[string][]*Snapshot{"vm": vms, "disk": disks[:8]} {
		remove, held, _ := RetentionPlan(sns, RetentionPolicy{KeepLast: 5}, nil)
		if len(held) != 1 {
			t.Fatalf("%s: held %v", name, held)
		}
		for _, sn := range remove {
			if sn == sns[2] {
				t.Errorf("%s: the newest backup that has it is removed", name)
			}
		}
		if want := len(sns) - 6; len(remove) != want {
			t.Errorf("%s: %d removed, want %d", name, len(remove), want)
		}
	}
	// Taken out of the job on purpose: nothing is held.
	for _, sn := range vms {
		sn.Stats.Missing = nil
	}
	if _, held, _ := RetentionPlan(vms, RetentionPolicy{KeepLast: 5}, nil); len(held) != 0 {
		t.Errorf("held %v although nothing is missing", held)
	}
}

// A split VMware backup: the part of the connection's proxy misses a VM
// whose last backup another proxy made; and one that moved is not held.
func TestMissingAcrossTheProxiesOfASplitBackup(t *testing.T) {
	now := time.Now()
	mk := func(day int, part string, vmid int, missing ...string) *Snapshot {
		return &Snapshot{ID: Hash([]byte(fmt.Sprint(part, day))), Time: now.AddDate(0, 0, day-20), Tags: []string{part}, Guests: []Guest{{Platform: "vmware", VMID: vmid, Name: fmt.Sprint("vm", vmid)}}, Stats: SnapshotStats{Missing: missing}}
	}
	last := mk(1, "proxy:2", 11)
	b := []*Snapshot{mk(0, "proxy:2", 11), last}
	var a []*Snapshot
	for i := 2; i < 8; i++ {
		b = append(b, mk(i, "proxy:2", 12))
		a = append(a, mk(i, "proxy:1", 10, MissingGuest(11)))
	}
	remove, held, _ := RetentionPlan(b, RetentionPolicy{KeepLast: 3}, nil, a...)
	if len(held) != 1 || len(remove) != 4 {
		t.Fatalf("held %v, %d removed", held, len(remove))
	}
	for _, sn := range remove {
		if sn == last {
			t.Error("the last backup of the missing VM is removed")
		}
	}
	a = append(a, mk(9, "proxy:1", 11)) // back, on the other proxy
	if _, held, _ := RetentionPlan(b, RetentionPolicy{KeepLast: 3}, nil, a...); len(held) != 0 {
		t.Errorf("held %v although a newer backup has it", held)
	}
}
