package sysbackup

import (
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
)

func TestCheckSectors(t *testing.T) {
	const mib = 1 << 20
	p := map[int]repo.SystemPartition{1: {Number: 1, Start: mib, Size: 512 * mib}, 5: {Number: 5, Start: 600 * mib, Size: 10 * mib}}
	sizes := map[int]uint64{1: 512 * mib, 5: 10 * mib}
	if err := checkSectors("gpt", p, sizes, 4096); err != nil {
		t.Error(err)
	}
	if checkSectors("dos", p, sizes, 512) == nil {
		t.Error("logical partition accepted")
	}
	p[1] = repo.SystemPartition{Number: 1, Start: 63 * 512, Size: 512 * mib}
	if err := checkSectors("gpt", p, sizes, 512); err != nil {
		t.Error(err)
	}
	if checkSectors("gpt", p, sizes, 4096) == nil {
		t.Error("a start at sector 63 accepted on 4096-byte sectors")
	}
}

func TestLayoutRootAndESP(t *testing.T) {
	lay := &repo.SystemLayout{FileSystems: []repo.SystemFS{{Type: "ext4", MountPoint: "/boot"}}}
	if hasRoot(lay) || hasESP(lay) {
		t.Error("found what is not there")
	}
	lay.FileSystems = append(lay.FileSystems, repo.SystemFS{Type: "xfs", MountPoint: "/"}, repo.SystemFS{Type: "vfat", MountPoint: "/boot/efi"})
	if !hasRoot(lay) || !hasESP(lay) {
		t.Error("not found")
	}
}
