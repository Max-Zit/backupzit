package recovery

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/imaging"
)

// CloneJob is one disk clone: the content of the source disk is written to
// the target disk like an image restore, with the layout options of the
// restore.
type CloneJob struct {
	SourceDisk int
	TargetDisk int
	// TargetID is the disk the clone was confirmed for. Run refuses a
	// disk with that number that is another one. Nil checks the number
	// only.
	TargetID *imaging.DiskIdentity
	// SourceID is the source disk as read when the clone was planned. Run
	// refuses a disk with that number that is another one (disk numbers
	// shift when a USB disk is plugged in or out; 0.72 review R1-10). Nil
	// checks the number only.
	SourceID *imaging.DiskIdentity
	// Partitions limits the clone to these partition numbers of the
	// source; the others are created empty. With a layout it is not used.
	Partitions []int
	// Layout places the partitions on the target disk (moved, resized,
	// left out); nil keeps the source's layout.
	Layout *imaging.Layout
	// NewHardware prepares the cloned Windows for this machine; drivers
	// from DriverDirs and the recovery medium are added.
	NewHardware bool
	DriverDirs  []string
	KeepOffline bool
	// Delta skips the blocks that the target disk already holds
	// (imaging.DeltaAuto, DeltaOn); without it every block is copied.
	Delta imaging.DeltaMode
	// Protect lists paths whose disks must not be the target: the list of
	// the restore job (recovery medium, access packages).
	Protect []string
}

// Check validates the job against the local disks. protected maps disk
// numbers that must not be written to the reason.
func (j CloneJob) Check(disks []imaging.Disk, protected map[int]string) error {
	var src, target *imaging.Disk
	for i := range disks {
		if disks[i].Number == j.SourceDisk {
			src = &disks[i]
		}
		if disks[i].Number == j.TargetDisk {
			target = &disks[i]
		}
	}
	if src == nil {
		return fmt.Errorf("source disk %d not found", j.SourceDisk)
	}
	if target == nil {
		return fmt.Errorf("target disk %d not found", j.TargetDisk)
	}
	if src.Number == target.Number {
		return fmt.Errorf("disk %d cannot be cloned onto itself", src.Number)
	}
	if j.SourceID != nil {
		if err := j.SourceID.Matches(*src); err != nil {
			return fmt.Errorf("source disk %d is not the disk chosen for the clone (%v); disk numbers change when disks are plugged in or out: choose the source again", src.Number, err)
		}
	}
	if src.Style != imaging.StyleGPT && src.Style != imaging.StyleMBR {
		return fmt.Errorf("source disk %d has no partition table", src.Number)
	}
	if target.System {
		return fmt.Errorf("disk %d holds the running Windows", j.TargetDisk)
	}
	if why, ok := protected[j.TargetDisk]; ok {
		return fmt.Errorf("disk %d holds %s and cannot be the target", j.TargetDisk, why)
	}
	if target.SectorSize != src.SectorSize {
		return fmt.Errorf("target disk has %d byte sectors, source disk has %d", target.SectorSize, src.SectorSize)
	}
	img := imaging.CloneCheckImage(src)
	if j.Partitions != nil && len(j.Partitions) == 0 {
		return errors.New("no partition selected")
	}
	for _, n := range j.Partitions {
		var found bool
		for i := range img.Partitions {
			if img.Partitions[i].Number == n {
				found = true
			}
		}
		if !found {
			return fmt.Errorf("the source disk has no partition %d", n)
		}
	}
	if j.Layout != nil {
		if j.Partitions != nil {
			return errors.New("give the partitions to clone either in the layout or as a list, not both")
		}
		if j.Layout.DiskSize > target.Size {
			return fmt.Errorf("the layout was planned for a disk of %d bytes, disk %d has %d", j.Layout.DiskSize, j.TargetDisk, target.Size)
		}
		restored := 0
		for _, lp := range j.Layout.Partitions {
			if lp.Restore {
				restored++
			}
		}
		if restored == 0 {
			return errors.New("no partition selected")
		}
		if err := j.Layout.Validate(img, imaging.ShapeLimits(img)); err != nil {
			return err
		}
		if j.KeepOffline && j.Layout.Style != img.Style {
			return fmt.Errorf("a disk converted to %s cannot stay offline: its new EFI partition and boot files need it online. It gets new disk and partition IDs, so it can be online next to the old disk", strings.ToUpper(j.Layout.Style))
		}
		return nil
	}
	var needed uint64
	for _, p := range img.Partitions {
		needed = max(needed, p.Offset+p.Length)
	}
	if _, end := imaging.UsableRange(img.Style, target.Size, target.SectorSize); end < needed {
		return fmt.Errorf("target disk %d is too small: %d bytes, the source's partitions need %d", j.TargetDisk, target.Size, needed+(target.Size-end))
	}
	return nil
}

// SourceDiskPresent returns a disk other than the target that has the disk
// ID the clone writes: the source disk itself, still in this computer.
// Windows keeps the clone offline while both are in (#61), so what needs
// its volumes cannot run: extending larger partitions, boot files, new
// hardware.
func (j CloneJob) SourceDiskPresent(disks []imaging.Disk) (int, bool) {
	for i := range disks {
		if disks[i].Number == j.SourceDisk {
			src := &disks[i]
			if j.Layout != nil && j.Layout.Style != src.Style {
				return 0, false // a converted disk gets new IDs
			}
			return imaging.DiskWithID(disks, j.TargetDisk, src.Style, src.GPTDiskID, src.MBRSignature)
		}
	}
	return 0, false
}

// RunClone executes the clone: the copy and the preparation for new
// hardware. It has no verification step (there is no backup to check);
// the delta read of the target replaces part of it.
func RunClone(ctx context.Context, j CloneJob, progress Progress, log *Logger) (*Result, error) {
	// The disks as they are now, not as they were when the job was made.
	disks, err := imaging.ListDisks()
	if err != nil {
		return nil, err
	}
	if err := j.Check(disks, ProtectedDisks(disks, j.Protect)); err != nil {
		log.Printf("refused: %v", err)
		return nil, err
	}
	var src *imaging.Disk
	for i := range disks {
		if disks[i].Number == j.SourceDisk {
			src = &disks[i]
		}
	}
	if only := j.Partitions; only != nil {
		log.Printf("partitions: %v", only)
	}
	if j.Layout != nil {
		for _, lp := range j.Layout.Partitions {
			log.Printf("layout: partition %d at %d, %d bytes, restore %v", lp.Source, lp.Offset, lp.Length, lp.Restore)
		}
	}
	log.Printf("clone: disk %d (%s) to disk %d", src.Number, strings.TrimSpace(src.Model), j.TargetDisk)

	var p func(done, total uint64)
	if progress != nil {
		p = func(done, total uint64) { progress("write", done, total) }
	}
	st, err := imaging.Clone(ctx, imaging.CloneOptions{
		SourceDisk: j.SourceDisk, TargetDisk: j.TargetDisk, Identity: j.TargetID, SourceID: j.SourceID,
		Partitions: j.Partitions, Layout: j.Layout, KeepOffline: j.KeepOffline,
		Progress: p, Delta: j.Delta,
	})
	res := &Result{Restore: st}
	if err != nil {
		log.Printf("clone failed: %v", err)
		return res, err
	}
	if st.Delta {
		log.Printf("delta clone: %d of %d bytes on the target were already identical", st.BytesEqual, st.BytesScanned)
	}
	log.Printf("wrote %d partitions, %d bytes in %s", st.Partitions, st.BytesWritten, st.Duration.Round(time.Second))

	style := src.Style
	if j.Layout != nil {
		style = j.Layout.Style
	}
	// Every later step works on the disk as just written: same device,
	// with the new table's identifiers.
	ref := imaging.DiskRef{Number: j.TargetDisk, ID: st.Table}
	winAt, hasWindows := st.WindowsOffset, st.WindowsFound
	if !hasWindows {
		// A data disk needs no boot code (and waiting for its Windows
		// would only delay the result with a bogus warning).
		st.NeedMBRCode = false
	}
	logf := func(s string) { log.Printf("%s", s) }
	if !j.KeepOffline {
		finish := imaging.FinishLayout(ctx, ref, st, logf)
		res.Warnings = append(res.Warnings, finish...)
		res.Incomplete = res.Incomplete || len(finish) > 0
	} else if st.Moved || len(st.Grown) > 0 || len(st.CreatedEFI) > 0 {
		res.Incomplete = true
		res.Warnings = append(res.Warnings, "the disk stayed offline, so larger partitions were not extended and the boot files were not rebuilt: remove the old disk, bring this one online and run the boot repair of the recovery program")
	}
	// New boot files are needed where the BCD no longer finds Windows: on
	// MBR, where it refers to partition offsets, and after a conversion
	// (see Run for the reasoning; a clone keeps the source's GUIDs on the
	// same table style, like a same-style restore).
	needBoot := hasWindows && st.Moved && (style == imaging.StyleMBR || style != src.Style)
	if needBoot && !j.KeepOffline && !j.NewHardware {
		br, err := imaging.RebuildBoot(ctx, ref, winAt, logf)
		switch {
		case err != nil:
			res.Incomplete = true
			res.Warnings = append(res.Warnings, "rebuild the boot files: "+err.Error())
		default:
			res.Boot = br
			res.Incomplete = res.Incomplete || !br.Rebuilt
			res.Warnings = append(res.Warnings, br.Warnings...)
		}
	}
	if j.NewHardware && !j.KeepOffline {
		if progress != nil {
			progress("hardware", 0, 0)
		}
		dirs := append(imaging.RecoveryDriverDirs(), j.DriverDirs...)
		hw, err := imaging.PrepareForNewHardware(ctx, ref, dirs, func(s string) { log.Printf("new hardware: %s", s) })
		res.Hardware = hw
		if err != nil {
			res.Incomplete = true
			res.Warnings = append(res.Warnings, "preparing for new hardware failed: "+err.Error())
		} else {
			res.Incomplete = res.Incomplete || !hw.BootRebuilt
			res.Warnings = append(res.Warnings, hw.Warnings...)
		}
	}
	for _, w := range res.Warnings {
		log.Printf("warning: %s", w)
	}
	return res, nil
}
