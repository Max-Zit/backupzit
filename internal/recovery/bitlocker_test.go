package recovery

import (
	"fmt"
	"slices"
	"testing"

	"github.com/max-zit/backupzit/internal/imaging"
	"github.com/max-zit/backupzit/internal/repo"
)

// bitLockerImage: partition 1 is the EFI partition, 2 a BitLocker volume
// and 3 a plain NTFS volume, both read through a shadow copy; 4 is from
// an agent that did not record the origin, 5 was not backed up.
func bitLockerImage() *repo.DiskImage {
	on, off := true, false
	return &repo.DiskImage{Style: imaging.StyleGPT, Partitions: []repo.PartitionImage{
		{Number: 1, FileSystem: "FAT32", Included: true, Source: "live"},
		{Number: 2, FileSystem: "NTFS", Included: true, Source: "vss", BitLocker: &on},
		{Number: 3, FileSystem: "NTFS", Included: true, Source: "vss", BitLocker: &off},
		{Number: 4, FileSystem: "NTFS", Included: true, Source: "vss"},
		{Number: 5, FileSystem: "NTFS", BitLocker: &on},
	}}
}

func TestBitLockerOrigin(t *testing.T) {
	img := bitLockerImage()
	for _, tc := range []struct {
		only    []int
		on      []int
		unknown bool
	}{
		{nil, []int{2}, true},
		{[]int{1, 2, 3}, []int{2}, false},
		{[]int{1, 3}, nil, false},
		{[]int{4}, nil, true},
		{[]int{5}, nil, false}, // not backed up: created empty
		{[]int{}, nil, false},
	} {
		on, unknown := BitLockerOrigin(img, tc.only)
		if !slices.Equal(on, tc.on) || unknown != tc.unknown {
			t.Errorf("%v: on %v unknown %v, want %v %v", tc.only, on, unknown, tc.on, tc.unknown)
		}
	}
	// A partition read live (not NTFS, or no shadow copy) is never in
	// doubt: read raw, a BitLocker volume keeps its encryption.
	if _, unknown := BitLockerOrigin(img, []int{1}); unknown {
		t.Error("FAT32 partition read live counts as not known")
	}
}

// The restore warns for each restored partition that was a BitLocker
// volume, and only for those (#31).
func TestBitLockerWarnings(t *testing.T) {
	img := bitLockerImage()
	snap := &repo.Snapshot{Images: []repo.DiskImage{*img}}
	want := fmt.Sprintf(WarnBitLockerOff, 2)
	if on, unknown := (Job{Snapshot: snap, Image: 1}).BitLocker(); on != nil || unknown {
		t.Errorf("image out of range: %v %v", on, unknown)
	}
	for _, tc := range []struct {
		name string
		job  Job
		want []string
	}{
		{"whole disk", Job{Snapshot: snap}, []string{want}},
		{"chosen partitions", Job{Snapshot: snap, Partitions: []int{1, 3, 4}}, nil},
		{"layout", Job{Snapshot: snap, Layout: &imaging.Layout{Partitions: []imaging.LayoutPartition{{Source: 2, Restore: true}, {Source: 3, Restore: true}}}}, []string{want}},
		{"layout without it", Job{Snapshot: snap, Layout: &imaging.Layout{Partitions: []imaging.LayoutPartition{{Source: 2}, {Source: 3, Restore: true}}}}, nil},
		{"into a partition", Job{Snapshot: snap, Into: &PartitionTarget{Partition: 2}}, []string{want}},
		{"into a partition, plain", Job{Snapshot: snap, Into: &PartitionTarget{Partition: 3}}, nil},
	} {
		if got := tc.job.bitLockerWarnings(); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}
