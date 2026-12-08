package recovery

import (
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/imaging"
)

func cloneDisks() []imaging.Disk {
	return []imaging.Disk{
		{Number: 0, Size: 512 << 30, SectorSize: 512, Style: imaging.StyleGPT, GPTDiskID: "AAAA0000-0000-0000-0000-000000000000", System: true,
			Partitions: []imaging.Partition{{Number: 1, Offset: 1 << 20, Length: 100 << 20, MountPoints: []string{`C:\`}}}},
		{Number: 1, Size: 512 << 30, SectorSize: 512, Style: imaging.StyleGPT, GPTDiskID: "BBBB0000-0000-0000-0000-000000000000",
			Partitions: []imaging.Partition{{Number: 1}}},
		{Number: 2, Size: 512 << 30, SectorSize: 4096, Style: imaging.StyleGPT, GPTDiskID: "CCCC0000-0000-0000-0000-000000000000"},
		{Number: 3, Size: 2 << 20, SectorSize: 512, Style: imaging.StyleGPT, GPTDiskID: "DDDD0000-0000-0000-0000-000000000000"},
	}
}

// A clone is checked like a restore: the disks must exist and differ, the
// target must be writable, and the layout and the partition list must fit
// the source.
func TestCloneJobCheck(t *testing.T) {
	disks := cloneDisks()
	cases := []struct {
		job  CloneJob
		want string
	}{
		{CloneJob{SourceDisk: 0, TargetDisk: 1}, ""},
		{CloneJob{SourceDisk: 0, TargetDisk: 0}, "cannot be cloned onto itself"},
		{CloneJob{SourceDisk: 9, TargetDisk: 1}, "source disk 9 not found"},
		{CloneJob{SourceDisk: 0, TargetDisk: 9}, "target disk 9 not found"},
		{CloneJob{SourceDisk: 1, TargetDisk: 0}, "holds the running Windows"},
		{CloneJob{SourceDisk: 0, TargetDisk: 2}, "byte sectors"},
		{CloneJob{SourceDisk: 0, TargetDisk: 3}, "too small"},
		{CloneJob{SourceDisk: 0, TargetDisk: 1, Partitions: []int{7}}, "no partition 7"},
		{CloneJob{SourceDisk: 0, TargetDisk: 1, Partitions: []int{}}, "no partition selected"},
		{CloneJob{SourceDisk: 0, TargetDisk: 1, Layout: &imaging.Layout{Style: imaging.StyleGPT, DiskSize: 600 << 30, SectorSize: 512,
			Partitions: []imaging.LayoutPartition{{Source: 1, Offset: 1 << 20, Length: 100 << 20, Restore: true}}}}, "planned for a disk of"},
		{CloneJob{SourceDisk: 0, TargetDisk: 1, Layout: &imaging.Layout{Style: imaging.StyleGPT, DiskSize: 512 << 30, SectorSize: 512}}, "no partition selected"},
		{CloneJob{SourceDisk: 0, TargetDisk: 1, Layout: &imaging.Layout{Style: imaging.StyleGPT, DiskSize: 512 << 30, SectorSize: 512,
			Partitions: []imaging.LayoutPartition{{Source: 1, Offset: 1 << 20, Length: 100 << 20, Restore: true}}}}, ""},
		{CloneJob{SourceDisk: 0, TargetDisk: 1, KeepOffline: true, Layout: &imaging.Layout{Style: imaging.StyleMBR, DiskSize: 512 << 30, SectorSize: 512,
			Partitions: []imaging.LayoutPartition{{Source: 1, Offset: 1 << 20, Length: 100 << 20, Restore: true}}}}, "cannot stay offline"},
	}
	for i, x := range cases {
		err := x.job.Check(disks, nil)
		if x.want == "" {
			if err != nil {
				t.Errorf("case %d: %v", i, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), x.want) {
			t.Errorf("case %d: got %v, want it to contain %q", i, err, x.want)
		}
	}
	// A protected disk is not the target, like in a restore.
	err := (CloneJob{SourceDisk: 0, TargetDisk: 1}).Check(disks, map[int]string{1: "the repository"})
	if err == nil || !strings.Contains(err.Error(), "cannot be the target") {
		t.Errorf("protected target: %v", err)
	}
	// 0.72 review R1-10: the source is checked by identity, not only by
	// number (a USB disk plugged in shifts the numbers).
	id := disks[0].Identity()
	if err := (CloneJob{SourceDisk: 0, TargetDisk: 1, SourceID: &id}).Check(disks, nil); err != nil {
		t.Errorf("same source disk: %v", err)
	}
	shifted := cloneDisks()
	shifted[0].GPTDiskID, shifted[0].Serial = "EEEE0000-0000-0000-0000-000000000000", "USB-1"
	if err := (CloneJob{SourceDisk: 0, TargetDisk: 1, SourceID: &id}).Check(shifted, nil); err == nil || !strings.Contains(err.Error(), "not the disk chosen") {
		t.Errorf("another disk under the source's number: %v", err)
	}
}

// The source disk itself is the disk that has the ID the clone writes:
// Windows keeps the clone offline while both are in (#61).
func TestCloneJobSourceDiskPresent(t *testing.T) {
	j := CloneJob{SourceDisk: 0, TargetDisk: 1}
	n, ok := j.SourceDiskPresent(cloneDisks())
	if !ok || n != 0 {
		t.Errorf("SourceDiskPresent = %d, %v; want disk 0", n, ok)
	}
	// A converted layout gets new identifiers: no warning then.
	j.Layout = &imaging.Layout{Style: imaging.StyleMBR, DiskSize: 512 << 30, SectorSize: 512,
		Partitions: []imaging.LayoutPartition{{Source: 1, Offset: 1 << 20, Length: 100 << 20, Restore: true}}}
	if _, ok := j.SourceDiskPresent(cloneDisks()); ok {
		t.Error("a converted clone keeps no disk ID: no source present")
	}
}
