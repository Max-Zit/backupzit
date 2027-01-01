package imaging

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/max-zit/backupzit/internal/repo"
)

// ErrShrinkUnsupported is returned for a layout that makes a partition
// smaller than in the image that is not NTFS (only NTFS can be shrunk).
var ErrShrinkUnsupported = errors.New("only NTFS partitions can be restored smaller than they were backed up")

// partitionWrite is one partition of the target disk: where it goes and
// whether its contents come from the image.
type partitionWrite struct {
	Src     *repo.PartitionImage
	Offset  uint64
	Length  uint64
	Restore bool
	// Shrink is set when an NTFS partition becomes smaller: its file
	// system is shrunk while it is written.
	Shrink bool
	// Create is SourceNewEFI or SourceNewMSR for a partition that is not
	// in the image (style conversion), 0 otherwise.
	Create int
	// Converted is set when the partition table changes style: boot
	// sectors that count hidden sectors (MBR) are patched also when the
	// partition stays in place.
	Converted bool

	// The partition table entry in the target style.
	GPTType       string
	GPTID         string
	GPTAttributes uint64
	Name          string
	MBRType       byte
	Bootable      bool
}

// Moved tells whether the partition changes place or size.
func (w partitionWrite) Moved() bool {
	return w.Create != 0 || w.Offset != w.Src.Offset || w.Length != w.Src.Length
}

// Grown tells whether the partition becomes larger.
func (w partitionWrite) Grown() bool { return w.Length > w.Src.Length }

// restorePlan works out the partitions of the target disk: the image as
// it is, or the layout of opts.
func restorePlan(img *repo.DiskImage, opts RestoreOptions) ([]partitionWrite, error) {
	sel := func(p *repo.PartitionImage) bool {
		if !p.Included {
			return false
		}
		if opts.Partitions == nil {
			return true
		}
		for _, n := range opts.Partitions {
			if n == p.Number {
				return true
			}
		}
		return false
	}
	for _, n := range opts.Partitions {
		p := findPartition(img, n)
		if p == nil {
			return nil, fmt.Errorf("the image has no partition %d", n)
		}
		if !p.Included {
			return nil, fmt.Errorf("partition %d was not backed up", n)
		}
	}
	var out []partitionWrite
	if opts.Layout == nil {
		if err := checkImageShape(img); err != nil {
			return nil, err
		}
		for i := range img.Partitions {
			p := &img.Partitions[i]
			out = append(out, partitionWrite{Src: p, Offset: p.Offset, Length: p.Length, Restore: sel(p), Bootable: p.Bootable})
		}
		return entries(img, img.Style, out)
	}
	if opts.Partitions != nil {
		return nil, errors.New("give the partitions to restore either in the layout or as a list, not both")
	}
	l := opts.Layout
	if dynamicDisk(img) && (l.Style != img.Style || l.Moved(img)) {
		return nil, errDynamicLayout
	}
	// The shape is checked here too, not only by the callers: nothing
	// malformed may reach the disk.
	if err := l.Validate(img, ShapeLimits(img)); err != nil {
		return nil, err
	}
	for _, lp := range l.Partitions {
		p := layoutSource(img, lp)
		if p == nil {
			return nil, fmt.Errorf("the image has no partition %d", lp.Source)
		}
		if lp.Restore && !p.Included {
			return nil, fmt.Errorf("partition %d was not backed up", lp.Source)
		}
		w := partitionWrite{Src: p, Offset: lp.Offset, Length: lp.Length, Restore: lp.Restore, Bootable: lp.Active}
		if lp.Source < 0 {
			w.Create, w.Restore = lp.Source, false
		}
		if lp.Restore && lp.Length < p.Length {
			if !strings.EqualFold(p.FileSystem, "NTFS") || FixedSizeKind(p) {
				return nil, fmt.Errorf("partition %d: %w", lp.Source, ErrShrinkUnsupported)
			}
			w.Shrink = true
		}
		out = append(out, w)
	}
	return entries(img, l.Style, out)
}

// extendedType tells whether t is the MBR type of an extended partition, the
// container of logical drives.
func extendedType(t byte) bool { return t == 0x05 || t == 0x0F || t == 0x85 }

// errLogicalDrives is the warning of a backup whose disk checkImageShape will
// refuse: said while the machine still works, not first at the restore.
var errLogicalDrives = errors.New("it has an extended MBR partition with logical drives, and such a disk cannot be restored as a whole yet. Its files can be restored from this backup; back this computer up with a files job as well")

// hasLogicalDrives tells whether parts holds an extended partition.
func hasLogicalDrives(parts []Partition) bool {
	for _, p := range parts {
		if extendedType(p.MBRType) {
			return true
		}
	}
	return false
}

// checkImageShape refuses an image whose partitions cannot be written as
// they are: invalid places, overlaps, and MBR logical partitions (their
// extended container and links do not fit the four primary entries).
func checkImageShape(img *repo.DiskImage) error {
	parts := make([]*repo.PartitionImage, 0, len(img.Partitions))
	for i := range img.Partitions {
		p := &img.Partitions[i]
		if extendedType(p.MBRType) {
			return errors.New("the image has MBR logical partitions, which this restore does not support yet")
		}
		if err := checkImagePartition(p, img.SectorSize); err != nil {
			return err
		}
		parts = append(parts, p)
	}
	sort.Slice(parts, func(i, j int) bool { return parts[i].Offset < parts[j].Offset })
	for i := 1; i < len(parts); i++ {
		if parts[i].Offset < parts[i-1].Offset+parts[i-1].Length {
			return fmt.Errorf("partitions %d and %d of the image overlap", parts[i-1].Number, parts[i].Number)
		}
	}
	if img.Style == StyleMBR && len(parts) > 4 {
		return fmt.Errorf("the MBR image has %d partitions; an MBR disk holds 4", len(parts))
	}
	return nil
}

// entries fills in the partition table entries for the target style:
// types and IDs as in the image when the style stays, mapped types and
// new IDs when it changes.
func entries(img *repo.DiskImage, style string, ws []partitionWrite) ([]partitionWrite, error) {
	for i := range ws {
		w := &ws[i]
		p := w.Src
		w.Converted = img.Style != style
		switch style {
		case StyleGPT:
			w.GPTType = gptTypeFor(p)
			w.Name = p.Name
			w.GPTAttributes = p.GPTAttributes
			w.GPTID = p.GPTID
			if img.Style != StyleGPT || w.Create != 0 || w.GPTID == "" {
				id, err := NewGUID()
				if err != nil {
					return nil, err
				}
				w.GPTID = id
			}
			// Only a converted or new partition gets a name: a same-style
			// restore writes the image's entries unchanged.
			if w.Name == "" && (img.Style != StyleGPT || w.Create != 0) {
				switch w.GPTType {
				case GPTTypeRecovery:
					w.Name = "Recovery"
					w.GPTAttributes = 0x8000000000000001 // required, no drive letter
				case GPTTypeBasicData:
					w.Name = "Basic data partition"
				}
			}
		case StyleMBR:
			w.MBRType = mbrTypeFor(p)
		default:
			return nil, fmt.Errorf("unsupported partition style %q", style)
		}
		if style == StyleGPT {
			// Parsed now, not after the disk was wiped.
			if _, err := guidBytesPortable(w.GPTType); err != nil {
				return nil, fmt.Errorf("partition %d: type: %w", p.Number, err)
			}
			if _, err := guidBytesPortable(w.GPTID); err != nil {
				return nil, fmt.Errorf("partition %d: ID: %w", p.Number, err)
			}
		}
	}
	return ws, nil
}

// NewGUID returns a random (version 4) GUID as "XXXXXXXX-XXXX-...".
func NewGUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0F | 0x40
	b[8] = b[8]&0x3F | 0x80
	return strings.ToUpper(fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])), nil
}

// blockRel returns where block b of a partition goes within the target
// partition, and false for blocks past its end.
func (w partitionWrite) blockRel(b int) (uint64, bool) {
	bs := uint64(w.Src.BlockSize)
	if b < 0 || bs == 0 || uint64(b) > (w.Length-1)/bs { // also when b*bs would overflow
		return 0, false
	}
	return uint64(b) * bs, true
}

// blockOffset returns where block b of a partition goes on the target
// disk, and false for blocks past the end of the target partition.
func (w partitionWrite) blockOffset(b int) (uint64, bool) {
	rel, ok := w.blockRel(b)
	if !ok {
		return 0, false
	}
	return w.Offset + rel, true
}

// Boot sector fields shared by NTFS and FAT.
const bootHiddenSectors = 0x1C // uint32: sectors before the partition (MBR)

// bootSectorKind returns "ntfs", "fat32", "fat" or "" for a boot sector.
func bootSectorKind(b []byte) string {
	if len(b) < 512 || b[510] != 0x55 || b[511] != 0xAA {
		return ""
	}
	switch {
	case string(b[3:11]) == "NTFS    ":
		return "ntfs"
	case string(b[0x52:0x5A]) == "FAT32   ":
		return "fat32"
	case string(b[0x36:0x3E]) == "FAT16   " || string(b[0x36:0x3E]) == "FAT12   " || string(b[0x36:0x3B]) == "FAT  ":
		return "fat"
	}
	return ""
}

// patchHiddenSectors sets the number of sectors before the partition in
// an NTFS or FAT boot sector; on MBR disks Windows' boot code uses it to
// find the partition. It reports whether the sector was changed.
func patchHiddenSectors(b []byte, offset uint64, sectorSize uint32) bool {
	if bootSectorKind(b) == "" {
		return false
	}
	hidden := offset / uint64(sectorSize)
	if hidden > 0xFFFFFFFF {
		hidden = 0 // beyond 2 TiB the field cannot hold it; GPT ignores it
	}
	if binary.LittleEndian.Uint32(b[bootHiddenSectors:]) == uint32(hidden) {
		return false
	}
	binary.LittleEndian.PutUint32(b[bootHiddenSectors:], uint32(hidden))
	return true
}

// backupBootSectors returns the offsets (relative to the partition) of
// the backup copies of a boot sector: NTFS keeps one in the last sector
// of the volume, FAT32 in sector 6.
func backupBootSectors(b []byte, sectorSize uint32) []uint64 {
	switch bootSectorKind(b) {
	case "ntfs":
		g, err := ParseNTFSBoot(b)
		if err != nil {
			return nil
		}
		return []uint64{g.TotalSectors * uint64(g.BytesPerSector)}
	case "fat32":
		bs := uint64(binary.LittleEndian.Uint16(b[0x32:]))
		if bs == 0 || bs == 0xFFFF {
			return nil
		}
		return []uint64{bs * uint64(sectorSize)}
	}
	return nil
}

// samePlace tells whether the target disk had a partition exactly where w
// goes.
func samePlace(d *Disk, w partitionWrite) bool {
	for _, p := range d.Partitions {
		if p.Offset == w.Offset && p.Length == w.Length {
			return true
		}
	}
	return false
}

// clearEnds writes zeros over the first and the last MiB of a partition of
// size bytes (all of it when smaller), where file systems keep their boot
// sectors and their copies.
func clearEnds(w io.WriterAt, size uint64) error {
	const n = 1 << 20
	zero := make([]byte, min(n, size))
	if _, err := w.WriteAt(zero, 0); err != nil {
		return err
	}
	if size > n {
		tail := min(n, size-n)
		if _, err := w.WriteAt(zero[:tail], int64(size-tail)); err != nil { // #nosec G115 -- a partition size fits int64
			return err
		}
	}
	return nil
}
