package imaging

import (
	"errors"
	"io"
	"strings"

	"github.com/max-zit/backupzit/internal/repo"
)

// CloneOptions configure a clone: the content of a source disk is written
// to a target disk like an image restore, with the layout options of the
// restore (moved, resized, left out, GPT↔MBR).
type CloneOptions struct {
	// SourceDisk is the disk whose content is cloned.
	SourceDisk int
	TargetDisk int
	// Identity, when set, is the target disk the clone was confirmed for:
	// a disk with the same number that is another one is refused.
	Identity *DiskIdentity
	// SourceID, when set, is the source disk the clone was planned for: a
	// disk with the same number that is another one is refused.
	SourceID *DiskIdentity
	// Partitions limits the clone to these partition numbers of the
	// source; the others are created empty. Layout is not used then.
	Partitions []int
	// Layout places the partitions on the target disk (moved, resized,
	// left out); nil keeps the source's layout. With a layout,
	// Partitions is not used.
	Layout *Layout
	// Progress is called with the bytes the copy has worked through and
	// the total bytes of the copy, blocks skipped by the delta included.
	Progress func(done, total uint64)
	// Delta reads the target disk and skips the blocks that already hold
	// the content of the source: DeltaAuto probes and skips when it pays
	// off, DeltaOn always. The default ("" / DeltaOff) copies every block.
	Delta DeltaMode
	// KeepOffline leaves the target disk offline afterwards. Use it when
	// the source disk stays in this computer: Windows would otherwise
	// assign new disk and partition IDs to resolve the duplicate and the
	// clone would not start.
	KeepOffline bool
}

// CloneSource is a source disk looked at for a clone: its layout in image
// form, the resize limits of its partitions and their allocated blocks.
// The recovery program shows the limits in the layout editor; the clone
// itself reads a fresh one.
type CloneSource struct {
	Disk   Disk
	Image  repo.DiskImage
	Limits map[int]PartitionLimits
	Used   map[int]UsedBlocks
	// WindowsPartition is the number of the partition that holds a
	// Windows installation, 0 when none does.
	WindowsPartition int
}

// UsedBlocks reports the allocated blocks of a partition of a clone
// source: one bool per BlockSize block, indexed like the restore's block
// loop. nil means "copy every block": the partition has no readable volume
// (no file system, locked with BitLocker), so its free space cannot be
// told from data.
type UsedBlocks []bool

// cloneDiskImage writes the source disk as an image the restore machinery
// understands: its layout with one entry per partition, marked included,
// with the geometry the write loop needs. used holds the allocation
// bitmaps of the partitions by number; a partition without one is copied
// in full.
func cloneDiskImage(d *Disk, used map[int]UsedBlocks) *repo.DiskImage {
	img := &repo.DiskImage{
		Number: d.Number, Model: d.Model, Size: d.Size, SectorSize: d.SectorSize,
		Style: d.Style, GPTDiskID: d.GPTDiskID, MBRSignature: d.MBRSignature,
	}
	for _, p := range d.Partitions {
		pi := repo.PartitionImage{
			Number: p.Number, Offset: p.Offset, Length: p.Length,
			GPTType: p.GPTType, GPTID: p.GPTID, GPTAttributes: p.GPTAttributes, Name: p.Name,
			MBRType: p.MBRType, Bootable: p.Bootable,
			MountPoints: p.MountPoints, FileSystem: p.FileSystem, Label: p.Label,
			// A clone reads like a backup without VSS: the source is offline,
			// so an unclean $LogFile keeps its partition at the source's
			// size, and data is never moved by a shrink.
			Source: "live", Included: true, BlockSize: BlockSize,
			Blocks: (p.Length + BlockSize - 1) / BlockSize,
		}
		if used[p.Number] != nil {
			pi.Method = "used-blocks"
			pi.StoredBytes = countUsed(used[p.Number]) * BlockSize
		} else {
			pi.Method = "full"
			pi.StoredBytes = pi.Blocks * BlockSize
		}
		img.Partitions = append(img.Partitions, pi)
	}
	return img
}

// CloneCheckImage returns a source disk in image form for checks: the
// layout to validate against, without reading volumes.
func CloneCheckImage(d *Disk) *repo.DiskImage { return cloneDiskImage(d, nil) }

// countUsed is the number of true values in u.
func countUsed(u UsedBlocks) uint64 {
	n := uint64(0)
	for _, ok := range u {
		if ok {
			n++
		}
	}
	return n
}

// cloneCandidates lists the blocks one cloned partition copies: the free
// blocks of a volume are neither read nor written, blocks past the target
// partition are not written, and a block cut by a shrink cannot be
// compared. It mirrors deltaCandidates, with the source's allocation
// bitmap in place of the image's block map.
func cloneCandidates(w partitionWrite, used UsedBlocks) []deltaCandidate {
	bs := uint64(w.Src.BlockSize)
	if bs == 0 {
		return nil
	}
	blocks := w.Src.Blocks
	if used != nil {
		blocks = min(blocks, uint64(len(used)))
	}
	var out []deltaCandidate
	for b := uint64(0); b < blocks; b++ {
		if used != nil && !used[b] {
			continue // free space: neither read nor written
		}
		rel, ok := w.blockRel(int(b))
		if !ok {
			continue
		}
		n := min(bs, w.Src.Length-b*bs)
		full := rel+n <= w.Length
		if !full {
			n = w.Length - rel
		}
		out = append(out, deltaCandidate{b: int(b), rel: rel, n: n, full: full})
	}
	return out
}

// limitsOfReader works out how far a partition can be resized whose file
// system is on src (the whole of it, like on a disk), whatever holds it: a
// repository, a disk. It is the body of LimitsForPartition.
func limitsOfReader(src io.ReaderAt, p *repo.PartitionImage) PartitionLimits {
	if FixedSizeKind(p) {
		return PartitionLimits{Reason: Partition{GPTType: p.GPTType, MBRType: p.MBRType}.Kind() + " partitions keep their size", Why: ReasonFixedSize}
	}
	if IsBitLockerRaw(src) {
		return PartitionLimits{Reason: BitLockerRawReason, Why: ReasonBitLocker}
	}
	if !strings.EqualFold(p.FileSystem, "NTFS") {
		fs := p.FileSystem
		if fs == "" {
			fs = "unknown file system"
		}
		return PartitionLimits{Reason: fs + " is not resized", Why: ReasonFileSystem}
	}
	u, err := MeasureNTFS(src)
	if err != nil {
		if errors.Is(err, ErrNotNTFS) {
			return PartitionLimits{Reason: "read encrypted (BitLocker) or not readable as NTFS", Why: ReasonNotNTFS}
		}
		return PartitionLimits{Reason: err.Error(), Why: ReasonError}
	}
	return shrinkLimits(src, p, u)
}

// HasWindowsOn tells whether the partition on src (the whole of it, like
// on a disk) holds a Windows installation: its SYSTEM registry hive.
func HasWindowsOn(src io.ReaderAt) bool {
	v, err := OpenNTFS(src)
	if err != nil {
		return false
	}
	_, err = v.Stat(`\Windows\System32\config\SYSTEM`)
	return err == nil
}
