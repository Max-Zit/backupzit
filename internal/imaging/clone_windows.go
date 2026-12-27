//go:build windows

package imaging

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/imaging/ntfsresize"
	"golang.org/x/sys/windows"
)

// dismountSource locks and dismounts the volumes of the source disk, best
// effort: the file system metadata then stops changing and its $LogFile
// says whether the volume was shut down cleanly (a mounted volume has an
// open $LogFile, which would refuse every shrink). What holds a volume
// open (antivirus, indexing) leaves it mounted; a shrink then stays
// refused, the copy itself does not care. The handles stay open until the
// caller closes them.
func dismountSource(d *Disk) []windows.Handle {
	var hs []windows.Handle
	for _, p := range d.Partitions {
		if p.VolumeGUIDPath == "" {
			continue
		}
		if h, err := lockVolume(p.VolumeGUIDPath); err == nil {
			hs = append(hs, h)
		}
	}
	return hs
}

// The volume operations of a clone's source (variables for tests).
var (
	lockSourceVolume = func(guidPath string) (windows.Handle, error) {
		h, err := openDevice(strings.TrimSuffix(guidPath, `\`), true)
		if err != nil {
			return 0, err
		}
		if _, err := ioctl(h, fsctlLockVolume, nil, 0); err != nil {
			_ = windows.CloseHandle(h)
			return 0, err
		}
		return h, nil
	}
	dismountSourceVolume = func(h windows.Handle) error {
		_, err := ioctl(h, fsctlDismountVolume, nil, 0)
		return err
	}
	usedOfLockedVolume = func(h windows.Handle, srcF *os.File, d *Disk, p *Partition) UsedBlocks {
		if !strings.EqualFold(p.FileSystem, "NTFS") || IsBitLockerRaw(partitionReader(srcF, p.Offset, p.Length, d.SectorSize)) {
			return nil
		}
		used, err := usedBlocks(h, *p, true)
		if err != nil {
			return nil
		}
		return used
	}
	closeSourceVolume = func(h windows.Handle) { _ = windows.CloseHandle(h) }
)

// lockCloneSource locks every volume of the clone's source disk, reads its
// allocated blocks while it is locked (nothing can allocate clusters after
// the read) and dismounts it; the handles stay open until the caller
// closes them. A volume that cannot be locked is in use (an open file, a
// log): it would change during the copy and the clone would be
// inconsistent, so the clone is refused before the target is touched
// (0.72 review R1-4).
func lockCloneSource(srcF *os.File, d *Disk) ([]windows.Handle, map[int]UsedBlocks, error) {
	var hs []windows.Handle
	fail := func(err error) ([]windows.Handle, map[int]UsedBlocks, error) {
		for _, h := range hs {
			closeSourceVolume(h)
		}
		return nil, nil, err
	}
	used := map[int]UsedBlocks{}
	for i := range d.Partitions {
		p := &d.Partitions[i]
		if p.VolumeGUIDPath == "" {
			used[p.Number] = nil // no volume: copied in full
			continue
		}
		name := p.VolumeGUIDPath
		if len(p.MountPoints) > 0 {
			name = p.MountPoints[0]
		}
		h, err := lockSourceVolume(p.VolumeGUIDPath)
		if err != nil {
			return fail(fmt.Errorf("volume %s on the source disk is in use (%v): close what uses it and start the clone again", name, err))
		}
		hs = append(hs, h)
		used[p.Number] = usedOfLockedVolume(h, srcF, d, p)
		if err := dismountSourceVolume(h); err != nil {
			return fail(fmt.Errorf("volume %s on the source disk cannot be dismounted: %w", name, err))
		}
	}
	return hs, used, nil
}

func closeHandles(hs []windows.Handle) {
	for _, h := range hs {
		_ = windows.CloseHandle(h)
	}
}

// partitionReader reads one partition of the source disk with every read
// widened to whole sectors: raw Windows disk devices refuse unaligned
// reads, and the NTFS tools read in whatever sizes the file system has.
func partitionReader(srcF *os.File, offset, length uint64, sectorSize uint32) *ntfsresize.AlignedReader {
	return ntfsresize.NewAlignedReader(srcF, int64(offset), int64(length), int(sectorSize)) // #nosec G115 -- disk offsets and sizes fit int64
}

// ReadCloneSource lists what a clone of a disk needs: the layout, the
// resize limits and the allocated blocks of every partition. The volumes
// of NTFS partitions are read through their volume handles, like a backup
// does; a partition without a readable volume (no file system, locked
// with BitLocker) is copied in full. It opens the source disk read-only;
// nothing on it is changed.
func ReadCloneSource(disk int) (*CloneSource, error) {
	disks, err := ListDisks()
	if err != nil {
		return nil, err
	}
	var d *Disk
	for i := range disks {
		if disks[i].Number == disk {
			d = &disks[i]
		}
	}
	if d == nil {
		return nil, fmt.Errorf("source disk %d not found", disk)
	}
	if d.Style != StyleGPT && d.Style != StyleMBR {
		return nil, fmt.Errorf("source disk %d has no partition table", disk)
	}
	srcF, err := openSourceDisk(d.Number)
	if err != nil {
		return nil, err
	}
	defer srcF.Close()

	used := map[int]UsedBlocks{}
	for i := range d.Partitions {
		used[d.Partitions[i].Number] = cloneUsedBlocksOf(srcF, d, &d.Partitions[i])
	}
	// Dismount the volumes before the file system is read: metadata of a
	// mounted volume is changing and its $LogFile is open, which reads as
	// "not shut down cleanly" and refuses every shrink.
	handles := dismountSource(d)
	defer closeHandles(handles)
	cs := &CloneSource{Used: used}
	img := cloneDiskImage(d, used)
	limits := map[int]PartitionLimits{}
	for i := range img.Partitions {
		p := &img.Partitions[i]
		rd := partitionReader(srcF, p.Offset, p.Length, d.SectorSize)
		limits[p.Number] = limitsOfReader(rd, p)
		if cs.WindowsPartition == 0 && strings.EqualFold(p.FileSystem, "NTFS") && HasWindowsOn(rd) {
			cs.WindowsPartition = p.Number
		}
	}
	cs.Disk, cs.Image, cs.Limits = *d, *img, limits
	return cs, nil
}

// openSourceDisk opens a physical disk for reading.
func openSourceDisk(number int) (*os.File, error) {
	h, err := openDevice(physicalDrivePath(number), false)
	if err != nil {
		return nil, fmt.Errorf("open disk %d: %w", number, err)
	}
	f := os.NewFile(uintptr(h), physicalDrivePath(number))
	return f, nil
}

// cloneUsedBlocks returns the allocated blocks of the NTFS volume of a
// source partition, or nil to copy the partition in full: without a
// volume (no file system, locked with BitLocker) free space cannot be
// told from data.
func cloneUsedBlocks(p *Partition) UsedBlocks {
	if !strings.EqualFold(p.FileSystem, "NTFS") || p.VolumeGUIDPath == "" {
		return nil
	}
	h, err := openDevice(strings.TrimSuffix(p.VolumeGUIDPath, `\`), false)
	if err != nil {
		return nil
	}
	defer windows.CloseHandle(h) //nolint:staticcheck -- os.NewFile is not used for the volume
	used, err := usedBlocks(h, *p, true)
	if err != nil {
		return nil
	}
	return used
}

// mountedVolumes says whether any volume of the disk is mounted: the disk
// is in use by the running Windows then.
func mountedVolumes(d *Disk) bool {
	for _, p := range d.Partitions {
		if len(p.MountPoints) > 0 {
			return true
		}
	}
	return false
}

// cloneDeltaOn decides whether the copy compares against the target: on
// when DeltaOn, a probe in auto mode, small copies always compared.
func cloneDeltaOn(src, tgt io.ReaderAt, w partitionWrite, cand []deltaCandidate, mode DeltaMode) bool {
	switch mode {
	case DeltaOn:
		return true
	case DeltaAuto:
		var total uint64
		for _, c := range cand {
			total += c.n
		}
		if total <= deltaProbeSmallBound {
			return true
		}
		return cloneProbeShare(src, tgt, w, cand) >= deltaProbeMinShare
	default:
		return false
	}
}

// cloneProbeShare samples evenly spread blocks, comparing source and
// target, and returns the share already equal.
func cloneProbeShare(src, tgt io.ReaderAt, w partitionWrite, cand []deltaCandidate) float64 {
	var full []deltaCandidate
	for _, c := range cand {
		if c.full {
			full = append(full, c)
		}
	}
	if len(full) == 0 {
		return 0
	}
	step := max(1, len(full)/deltaProbeBlocks)
	bs := make([]byte, BlockSize)
	bt := make([]byte, BlockSize)
	matches, samples := 0, 0
	for i := 0; i < len(full); i += step {
		c := full[i]
		if _, err := src.ReadAt(bs[:c.n], int64(w.Src.Offset+c.rel)); err != nil { // #nosec G115 -- disk offsets and sizes fit int64
			continue
		}
		if _, err := tgt.ReadAt(bt[:c.n], int64(w.Offset+c.rel)); err != nil { // #nosec G115 -- disk offsets and sizes fit int64
			continue
		}
		samples++
		if string(bs[:c.n]) == string(bt[:c.n]) {
			matches++
		}
	}
	if samples == 0 {
		return 0
	}
	return float64(matches) / float64(samples)
}

// writeClonedPartition copies the blocks of one partition from the source
// disk to its place on the target, skipping what the target already holds
// when delta is on; then it shrinks its file system (sp, if set) and fixes
// the boot sector of a moved partition, like writePartition does for an
// image. written is called with each block's size, skipped ones included.
func writeClonedPartition(ctx context.Context, src, f *os.File, w partitionWrite, used UsedBlocks, sp *ntfsresize.Plan, sectorSize uint32, st *RestoreStats, written func(uint64), mode DeltaMode) error {
	p := w.Src
	cand := cloneCandidates(w, used)
	delta := cloneDeltaOn(src, f, w, cand, mode)
	if delta {
		st.Delta = true
	}
	// Every block goes through both partitions' bounds, and reads and
	// writes stay inside [Offset, Offset+Length).
	part := &sectionWriter{f: f, base: w.Offset, size: w.Length}
	bs := make([]byte, BlockSize)
	bt := make([]byte, BlockSize)
	for _, c := range cand {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := src.ReadAt(bs[:c.n], int64(p.Offset+c.rel)); err != nil { // #nosec G115 -- disk offsets and sizes fit int64
			return fmt.Errorf("partition %d block %d: read: %w", p.Number, c.b, err)
		}
		if delta {
			if _, err := f.ReadAt(bt[:c.n], int64(w.Offset+c.rel)); err == nil && string(bs[:c.n]) == string(bt[:c.n]) { // #nosec G115 -- disk offsets and sizes fit int64
				st.BytesScanned += c.n
				st.BytesEqual += c.n
				written(c.n)
				continue // the target disk already holds this block
			}
			st.BytesScanned += c.n
		}
		if _, err := part.WriteAt(bs[:c.n], int64(c.rel)); err != nil { // #nosec G115 -- disk offsets and sizes fit int64
			return fmt.Errorf("partition %d block %d: write: %w", p.Number, c.b, err)
		}
		st.BytesWritten += c.n
		written(c.n)
	}
	return finishWrittenPartition(f, w, sp, sectorSize, st)
}

// Clone copies the content of the source disk to the target disk like an
// image restore, with the restore's layout options: the source's layout,
// or opts.Layout (moved, resized, left out, GPT↔MBR). It reuses the
// restore's checks and steps; the content comes from the source disk
// instead of the repository.
func Clone(ctx context.Context, opts CloneOptions) (*RestoreStats, error) {
	if opts.SourceDisk < 0 || opts.TargetDisk < 0 {
		return nil, errors.New("source and target disk are required")
	}
	start := time.Now()
	disks, err := ListDisks()
	if err != nil {
		return nil, err
	}
	var src, target *Disk
	for i := range disks {
		if disks[i].Number == opts.SourceDisk {
			src = &disks[i]
		}
		if disks[i].Number == opts.TargetDisk {
			target = &disks[i]
		}
	}
	if src == nil {
		return nil, fmt.Errorf("source disk %d not found", opts.SourceDisk)
	}
	if target == nil {
		return nil, fmt.Errorf("target disk %d not found", opts.TargetDisk)
	}
	if src.Number == target.Number {
		return nil, fmt.Errorf("disk %d cannot be cloned onto itself", src.Number)
	}
	if opts.SourceID != nil {
		if err := opts.SourceID.Matches(*src); err != nil {
			return nil, fmt.Errorf("source disk %d is not the disk chosen for the clone: %w", src.Number, err)
		}
	}
	if src.Style != StyleGPT && src.Style != StyleMBR {
		return nil, fmt.Errorf("source disk %d has no partition table", src.Number)
	}
	if target.System {
		return nil, fmt.Errorf("disk %d holds the running Windows installation and cannot be overwritten", target.Number)
	}
	if target.SectorSize != src.SectorSize {
		return nil, fmt.Errorf("target disk has %d byte sectors, source disk has %d", target.SectorSize, src.SectorSize)
	}
	// Outside Windows PE a running Windows may write to the source: only
	// disks without mounted volumes, truly offline ones, may be cloned.
	if !inWinPE() && mountedVolumes(src) {
		return nil, fmt.Errorf("disk %d is in use; boot the recovery medium and clone it from there", src.Number)
	}

	srcF, err := openSourceDisk(src.Number)
	if err != nil {
		return nil, err
	}
	defer srcF.Close()

	// The source as the restore sees a backup: layout, allocated blocks,
	// limits (those also decide the shrink planning). The volumes are
	// locked before their allocated blocks are read and dismounted after,
	// so the file system is at rest from the read to the end of the copy.
	handles, used, err := lockCloneSource(srcF, src)
	if err != nil {
		return nil, err
	}
	defer closeHandles(handles)
	img := cloneDiskImage(src, used)
	plan, err := restorePlan(img, RestoreOptions{TargetDisk: opts.TargetDisk, Partitions: opts.Partitions, Layout: opts.Layout})
	if err != nil {
		return nil, err
	}
	var last uint64
	for _, w := range plan {
		last = max(last, w.Offset+w.Length)
	}
	style := img.Style
	if opts.Layout != nil {
		style = opts.Layout.Style
	}
	if _, end := UsableRange(style, target.Size, target.SectorSize); end < last {
		return nil, fmt.Errorf("target disk %d is too small: %d bytes, the partitions need %d", opts.TargetDisk, target.Size, last+(target.Size-end))
	}

	if err := dynamicFits(img, target.Size); err != nil {
		return nil, err
	}

	// Plan the shrinking of NTFS partitions before the target is touched,
	// like a restore: a volume that cannot be shrunk leaves it as it was.
	shrinks := map[int]*ntfsresize.Plan{}
	for i, w := range plan {
		if w.Shrink {
			sp, err := planShrinkReader(partitionReader(srcF, w.Src.Offset, w.Src.Length, src.SectorSize), w) // #nosec G115 -- disk offsets and sizes fit int64
			if err != nil {
				return nil, err
			}
			shrinks[i] = sp
		}
	}

	diskID, sig := img.GPTDiskID, img.MBRSignature
	if style != img.Style {
		// A converted disk gets new identifiers; its boot files are
		// written afterwards anyway.
		if diskID, err = NewGUID(); err != nil {
			return nil, err
		}
		sig = newMBRSignature()
	}
	if style == StyleGPT {
		if _, err := guidBytesPortable(diskID); err != nil {
			return nil, fmt.Errorf("disk id of the source disk: %w", err)
		}
	}

	// Read the disk head the clone writes for an MBR disk: boot code and
	// disk signature, before the target is touched (a failing source read
	// leaves the target as it was).
	var head []byte
	var headTail uint32
	if style == StyleMBR && img.Style == StyleMBR {
		head = make([]byte, min(uint64(BlockSize), src.Size))
		if _, err := srcF.ReadAt(head, 0); err != nil {
			return nil, fmt.Errorf("disk %d: read disk head: %w", src.Number, err)
		}
		if len(head) < 440 {
			return nil, fmt.Errorf("disk head: %d bytes, too short for MBR boot code", len(head))
		}
		if head, headTail, err = withLDMTail(srcF, src, head); err != nil {
			return nil, fmt.Errorf("disk %d: read the description of the dynamic disk: %w", src.Number, err)
		}
	}

	// Find the Windows installation the clone writes, for the steps after
	// the data (boot files, new hardware), before the target is touched.
	var winAt uint64
	var hasWindows bool
	for i := range plan {
		w := &plan[i]
		if !w.Restore || !strings.EqualFold(w.Src.FileSystem, "NTFS") {
			continue
		}
		if HasWindowsOn(partitionReader(srcF, w.Src.Offset, w.Src.Length, src.SectorSize)) {
			winAt, hasWindows = w.Offset, true
			break
		}
	}

	// Try to lock and dismount volumes on the target disk, like a restore.
	for _, p := range target.Partitions {
		if p.VolumeGUIDPath == "" {
			continue
		}
		if h, err := lockVolume(p.VolumeGUIDPath); err == nil {
			defer windows.CloseHandle(h)
		}
	}
	dh, err := openTargetChecked(target.Number, opts.Identity)
	if err != nil {
		return nil, err
	}
	f := diskFile(dh, target.Number)
	defer f.Close()

	// Take the disk offline while writing so Windows does not mount the
	// new, still empty partitions.
	if err := setDiskOffline(dh, true); err != nil {
		return nil, fmt.Errorf("take target disk offline: %w", err)
	}
	defer func() {
		if !opts.KeepOffline {
			_ = setDiskOffline(dh, false)
		}
		_, _ = ioctl(dh, ioctlDiskUpdateProperties, nil, 0)
	}()

	if err := writeLayout(dh, style, diskID, sig, plan, img.SectorSize, target.Size); err != nil {
		return nil, fmt.Errorf("write partition table: %w", err)
	}

	if style == StyleMBR && img.Style == StyleMBR {
		if err := restoreMBRBootCode(f, img, head); err != nil {
			return nil, err
		}
		whole := *img
		whole.HeadTail = headTail
		if err := restoreLDM(f, &whole, head, target.Size); err != nil {
			return nil, err
		}
	}
	// A partition created empty where the target had none would show the
	// old contents of its sectors (the restore's clearEnds).
	for _, w := range plan {
		if w.Restore || samePlace(target, w) {
			continue
		}
		if err := clearEnds(&sectionWriter{f: f, base: w.Offset, size: w.Length}, w.Length); err != nil {
			return nil, fmt.Errorf("clear the new partition at %d: %w", w.Offset, err)
		}
	}

	var total uint64
	for _, w := range plan {
		if w.Restore {
			total += w.Src.StoredBytes
		}
	}
	st := &RestoreStats{NeedMBRCode: style == StyleMBR && img.Style != StyleMBR, WindowsFound: hasWindows, WindowsOffset: winAt}
	table := target.Identity().WithTable(style, diskID, sig)
	st.Table = &table
	for _, w := range plan {
		if w.Create == SourceNewEFI {
			st.CreatedEFI = append(st.CreatedEFI, w.Offset)
		}
	}
	for i, w := range plan {
		if !w.Restore {
			continue
		}
		err := writeClonedPartition(ctx, srcF, f, w, used[w.Src.Number], shrinks[i], img.SectorSize, st, func(n uint64) {
			if opts.Progress != nil {
				opts.Progress(st.BytesWritten+st.BytesEqual, total)
			}
		}, opts.Delta)
		if err != nil {
			return st, err
		}
	}
	if err := windows.FlushFileBuffers(dh); err != nil {
		return st, fmt.Errorf("flush: %w", err)
	}
	st.Duration = time.Since(start)
	return st, nil
}

// cloneUsedBlocksOf is cloneUsedBlocks for a partition of the source disk,
// except for a BitLocker volume that is unlocked: its allocation map is that
// of the decrypted file system, while the clone copies the encrypted sectors
// as they are on the disk, with BitLocker's own metadata, which the map does
// not cover. Such a partition is copied in full, like a locked one.
func cloneUsedBlocksOf(srcF *os.File, d *Disk, p *Partition) UsedBlocks {
	if IsBitLockerRaw(partitionReader(srcF, p.Offset, p.Length, d.SectorSize)) {
		return nil
	}
	return cloneUsedBlocks(p)
}
