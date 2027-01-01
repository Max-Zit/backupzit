package imaging

import (
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
)

// The backup of a disk with logical drives says that it cannot be restored as a
// whole; the restore refuses exactly those disks.
func TestLogicalDrivesToldByTheBackup(t *testing.T) {
	for _, typ := range []uint8{0x05, 0x0F, 0x85, 0x07, 0x27, 0xEF} {
		told := hasLogicalDrives([]Partition{{Number: 1, MBRType: 0x07}, {Number: 2, MBRType: typ}})
		refused := checkImageShape(&repo.DiskImage{Style: StyleMBR, SectorSize: 512, Partitions: []repo.PartitionImage{
			{Number: 1, Offset: mib, Length: 500 * mib, MBRType: 0x07}, {Number: 2, Offset: 501 * mib, Length: gib, MBRType: typ}}}) != nil
		if told != refused {
			t.Errorf("type %#x: told %v, refused %v", typ, told, refused)
		}
	}
}
