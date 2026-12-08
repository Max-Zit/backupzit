package agent

import (
	"fmt"
	"slices"
	"testing"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/recovery"
	"github.com/max-zit/backupzit/internal/repo"
)

// An image restore started from the console warns for each restored
// partition that was a BitLocker volume, and only for those; a snapshot
// of an older agent (field not set) restores with the result as before
// (#94).
func TestImageRestoreWarnsBitLockerOff(t *testing.T) {
	on, off := true, false
	sn := &repo.Snapshot{Images: []repo.DiskImage{
		{Partitions: []repo.PartitionImage{
			{Number: 1, FileSystem: "FAT32", Included: true, Source: "live"},
			{Number: 2, FileSystem: "NTFS", Included: true, Source: "vss", BitLocker: &on},
			{Number: 3, FileSystem: "NTFS", Included: true, Source: "vss", BitLocker: &off},
			{Number: 4, FileSystem: "NTFS", Included: false, BitLocker: &on}, // not backed up
		}},
		{Partitions: []repo.PartitionImage{
			{Number: 1, FileSystem: "NTFS", Included: true, Source: "vss"}, // older agent
		}},
	}}
	res := api.RunResult{Status: api.StatusSuccess}
	warnBitLockerOff(&res, sn, 0)
	if want := []string{fmt.Sprintf(recovery.WarnBitLockerOff, 2)}; res.Status != api.StatusWarning || !slices.Equal(res.Errors, want) {
		t.Errorf("BitLocker partition: %s %q, want warning %q", res.Status, res.Errors, want)
	}
	for _, idx := range []int{1, -1, 2} {
		res := api.RunResult{Status: api.StatusSuccess}
		warnBitLockerOff(&res, sn, idx)
		if res.Status != api.StatusSuccess || len(res.Errors) != 0 {
			t.Errorf("image %d: %s %q, want success without warnings", idx, res.Status, res.Errors)
		}
	}
}

// An image restore started from the console warns for each restored
// partition the disk could not read completely when it was backed up
// (#141); an image read completely restores as before.
func TestImageRestoreWarnsUnreadable(t *testing.T) {
	sn := &repo.Snapshot{Images: []repo.DiskImage{
		{Partitions: []repo.PartitionImage{
			{Number: 1, Included: true},
			{Number: 2, Included: true, UnreadableBytes: 8192, UnreadableCount: 2},
		}},
		{Partitions: []repo.PartitionImage{{Number: 1, Included: true}}},
	}}
	res := api.RunResult{Status: api.StatusSuccess}
	warnUnreadable(&res, sn, 0)
	if want := []string{fmt.Sprintf(recovery.WarnUnreadable, 2, 8)}; res.Status != api.StatusWarning || !slices.Equal(res.Errors, want) {
		t.Errorf("damaged partition: %s %q, want warning %q", res.Status, res.Errors, want)
	}
	for _, idx := range []int{1, -1, 2} {
		res := api.RunResult{Status: api.StatusSuccess}
		warnUnreadable(&res, sn, idx)
		if res.Status != api.StatusSuccess || len(res.Errors) != 0 {
			t.Errorf("image %d: %s %q, want success without warnings", idx, res.Status, res.Errors)
		}
	}
}
