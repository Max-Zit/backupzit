package agent

import (
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

// 0.70 review L4: a VM that keeps failing keeps its newest good restore
// point, although the snapshots of the failed runs (kept for the other VMs)
// fill the policy's slots. A VM that is just gone keeps normal retention.
func TestKeepLastGoodOfFailing(t *testing.T) {
	day := func(d int, guests []string, failed ...string) *repo.Snapshot {
		sn := &repo.Snapshot{Time: time.Date(2026, 12, d, 22, 0, 0, 0, time.UTC)}
		sn.ID[0] = byte(d)
		for _, g := range guests {
			sn.Guests = append(sn.Guests, repo.Guest{Name: g})
		}
		sn.Stats.Failed = failed
		return sn
	}
	d1 := day(1, []string{"X", "Y", "Z"})
	var mine []*repo.Snapshot
	mine = append(mine, d1)
	for d := 2; d <= 7; d++ {
		mine = append(mine, day(d, []string{"Y"}, "X")) // X fails, Z was deleted
	}
	// A policy that keeps the newest 6 would remove day 1.
	out, held := keepLastGoodOfFailing(mine, []*repo.Snapshot{d1})
	if len(out) != 0 || len(held) != 1 || held[0] != "X" {
		t.Fatalf("X failing: remove %d, held %v", len(out), held)
	}
	// Once X is backed up again, day 1 goes as the policy says.
	mine = append(mine, day(8, []string{"X", "Y"}))
	if out, held := keepLastGoodOfFailing(mine, []*repo.Snapshot{d1}); len(out) != 1 || len(held) != 0 {
		t.Fatalf("X back: remove %d, held %v", len(out), held)
	}
	// Z was not failed, only gone: its last restore point is not held.
	mine2 := []*repo.Snapshot{d1, day(2, []string{"X", "Y"}), day(3, []string{"X", "Y"})}
	if out, held := keepLastGoodOfFailing(mine2, []*repo.Snapshot{d1}); len(out) != 1 || len(held) != 0 {
		t.Fatalf("Z gone: remove %d, held %v", len(out), held)
	}
}

// 0.72 review R1-1: Proxmox records failed guests as "VM 101 (web)" or
// "CT 105", not by name; the failing guest's last good point must be held.
func TestKeepLastGoodOfFailingProxmox(t *testing.T) {
	web := repo.Guest{Platform: "proxmox", Type: "qemu", VMID: 101, Name: "web"}
	ct := repo.Guest{Platform: "proxmox", Type: "lxc", VMID: 105}
	db := repo.Guest{Platform: "proxmox", Type: "qemu", VMID: 102, Name: "db"}
	day := func(d int, guests []repo.Guest, failed ...string) *repo.Snapshot {
		sn := &repo.Snapshot{Time: time.Date(2026, 12, d, 22, 0, 0, 0, time.UTC), Guests: guests}
		sn.ID[0] = byte(d)
		sn.Stats.Failed = failed
		return sn
	}
	d1 := day(1, []repo.Guest{web, ct, db})
	mine := []*repo.Snapshot{d1}
	for d := 2; d <= 7; d++ {
		mine = append(mine, day(d, []repo.Guest{db}, "VM 101 (web)", "CT 105"))
	}
	out, held := keepLastGoodOfFailing(mine, []*repo.Snapshot{d1})
	if len(out) != 0 || len(held) != 2 || held[0] != "CT 105" || held[1] != "VM 101 (web)" {
		t.Fatalf("PVE guests failing: remove %d, held %v", len(out), held)
	}
}
