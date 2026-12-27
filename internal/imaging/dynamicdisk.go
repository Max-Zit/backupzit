package imaging

import (
	"fmt"
	"io"
	"strings"

	"github.com/max-zit/backupzit/internal/repo"
)

// gptTypeLDMData is a data partition of a dynamic disk, mbrTypeLDM the same
// on an MBR disk. gptTypeLDMMeta holds the description of the volumes on a
// GPT disk; an MBR disk has it in its last MiB (ldmTailSize), outside every
// partition.
const (
	gptTypeLDMData = "AF9B60A0-1431-4F62-BC68-3311714A69AD"
	gptTypeLDMMeta = "5808C8AA-7E8F-42E0-85D2-E1E90434CFB3"
	ldmTailSize    = 1 << 20
	mbrTypeLDM     = 0x42
)

var errDynamicLayout = fmt.Errorf("the image is of a dynamic disk: its partitions keep their place, size and partition style; restore it as it is to a disk of at least the same size")

// dynamicDisk tells whether img is of a dynamic disk.
func dynamicDisk(img *repo.DiskImage) bool {
	for _, p := range img.Partitions {
		if ldmType(p.GPTType, p.MBRType) {
			return true
		}
	}
	return false
}

func ldmType(gpt string, mbr uint8) bool {
	if gpt != "" {
		return strings.EqualFold(gpt, gptTypeLDMData) || strings.EqualFold(gpt, gptTypeLDMMeta)
	}
	return mbr == mbrTypeLDM
}

// dynamicFits refuses a target smaller than the disk of a dynamic image: the
// description of the volumes lies at a fixed place near its end.
func dynamicFits(img *repo.DiskImage, targetSize uint64) error {
	if dynamicDisk(img) && targetSize < img.Size {
		return fmt.Errorf("%w: %d bytes, the image is of a dynamic disk of %d bytes and needs at least as much", ErrTargetTooSmall, targetSize, img.Size)
	}
	return nil
}

// restoreLDM writes back what makes an MBR disk a dynamic one: the sectors
// between the partition table and the first partition, where the header
// that points to the description lies, and the description itself, at the
// place it had (the header names it by its sector). head is the disk head of
// the image, its last img.HeadTail bytes the end of the disk. A partition that
// reaches to the end of the disk is written afterwards and holds the same there.
func restoreLDM(f io.WriterAt, img *repo.DiskImage, head []byte, diskSize uint64) error {
	if img.HeadTail == 0 || diskSize < img.Size {
		return nil
	}
	first := uint64(len(head)) - uint64(img.HeadTail)
	tailAt := img.Size - uint64(img.HeadTail)
	gap := first
	for _, p := range img.Partitions {
		gap = min(gap, p.Offset)
	}
	if sec := uint64(img.SectorSize); gap > sec {
		if _, err := f.WriteAt(head[sec:gap], int64(sec)); err != nil { // #nosec G115 -- a sector size
			return fmt.Errorf("write the header of the dynamic disk: %w", err)
		}
	}
	if _, err := f.WriteAt(head[first:], int64(tailAt)); err != nil { // #nosec G115 -- the size of a disk
		return fmt.Errorf("write the description of the dynamic disk: %w", err)
	}
	return nil
}
