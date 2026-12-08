package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/imaging"
	"github.com/max-zit/backupzit/internal/recovery"
)

// cmdDiskClone copies a disk onto another one without a backup: like an
// image restore whose content comes from the source disk, with the
// restore's layout options. It runs in the recovery environment (Windows
// PE); a disk of the running Windows cannot be read consistently.
func cmdDiskClone(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("disk-clone", flag.ExitOnError)
	src := fs.Int("source-disk", -1, "disk number to clone (see: backupzit-agent disks)")
	target := fs.Int("target-disk", -1, "disk number to overwrite")
	confirm := fs.Bool("yes-erase-target", false, "confirm that all data on the target disk will be destroyed")
	keepOffline := fs.Bool("keep-offline", false, "leave the target disk offline (when the source disk is in the same machine)")
	parts := fs.String("partitions", "", "clone only these partitions, e.g. 1,3 (the others are created empty)")
	delta := fs.String("delta", "auto", "copy only blocks the target disk does not already hold: auto (probe the target first), on or off")
	fit := fs.Bool("fit", false, "fit the partitions to the target disk (the large partitions take up the space; see image-layout)")
	resize := fs.String("resize", "", "with --fit: set partition sizes, e.g. 3=200G")
	drop := fs.Bool("drop-others", false, "with --fit and --partitions: leave the other partitions out")
	style := fs.String("style", "", "convert the partition table: gpt (UEFI) or mbr (BIOS); implies --fit")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: backupzit-agent disk-clone --source-disk N --target-disk M [options]")
		fmt.Fprintln(os.Stderr, "Copies a disk onto another one without a backup, like an image restore whose content comes from the source disk.")
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)
	if *src < 0 || *target < 0 {
		fs.Usage()
		return errors.New("--source-disk and --target-disk are required")
	}
	if *src == *target {
		return fmt.Errorf("disk %d cannot be cloned onto itself", *src)
	}
	if !*confirm {
		return fmt.Errorf("this erases disk %d completely; add --yes-erase-target to continue", *target)
	}
	dm, err := imaging.ParseDeltaMode(*delta)
	if err != nil {
		return err
	}
	disks, err := imaging.ListDisks()
	if err != nil {
		return err
	}
	cs, err := imaging.ReadCloneSource(*src)
	if err != nil {
		return err
	}
	sel, err := parseInts(*parts)
	if err != nil {
		return err
	}
	srcID := cs.Disk.Identity() // the disk the layout was planned from (R1-10)
	job := recovery.CloneJob{SourceDisk: *src, TargetDisk: *target, SourceID: &srcID, KeepOffline: *keepOffline, Delta: dm,
		Protect: recovery.BootMediumPaths()}
	if *fit || *resize != "" || *style != "" {
		var size uint64
		for _, d := range disks {
			if d.Number == *target {
				size = d.Size
			}
		}
		if size == 0 {
			return fmt.Errorf("target disk %d not found", *target)
		}
		sizes, err := parseResizes(*resize)
		if err != nil {
			return err
		}
		img := &cs.Image
		lo := imaging.LayoutOptions{Restore: sel, DropOthers: *drop, Style: strings.ToLower(*style)}
		if lo.Style != "" {
			lo.WindowsPartition = cs.WindowsPartition
		}
		l, err := imaging.SuggestLayout(img, size, cs.Limits, lo)
		if err != nil {
			return err
		}
		for n, s := range sizes {
			if err := l.Resize(n, s); err != nil {
				return err
			}
		}
		if err := l.Validate(img, cs.Limits); err != nil {
			return err
		}
		needed, _ := imaging.NeededDiskSize(img, cs.Limits, lo)
		printImageLayout(os.Stdout, img, cs.Limits, l, size, needed)
		job.Layout, job.Partitions = l, nil
	} else {
		job.Partitions = sel
	}
	for _, d := range disks {
		if d.Number == *target {
			id := d.Identity()
			job.TargetID = &id
		}
	}
	if err := job.Check(disks, recovery.ProtectedDisks(disks, job.Protect)); err != nil {
		return err
	}
	if n, ok := job.SourceDiskPresent(disks); ok && !job.KeepOffline {
		fmt.Println(cloneSourceDiskWarning(n))
	}
	fmt.Printf("cloning disk %d (%s) to disk %d (%s)\n", cs.Disk.Number, strings.TrimSpace(cs.Disk.Model), *target, diskModel(disks, *target))
	copied := progressPrinter("copied")
	log := recovery.NewLogger(nil, func(s string) { fmt.Println(" ", s) })
	res, err := recovery.RunClone(ctx, job, func(phase string, done, total uint64) {
		if phase == "write" {
			copied(done, total)
		}
	}, log)
	if err != nil {
		return err
	}
	st := res.Restore
	fmt.Printf("cloned %d partitions, %s written in %s\n", st.Partitions, humanBytes(st.BytesWritten), st.Duration.Round(time.Second))
	if st.Delta {
		fmt.Printf("  delta: %s of %s read on the target were already identical\n", humanBytes(st.BytesEqual), humanBytes(st.BytesScanned))
	}
	for _, w := range res.Warnings {
		fmt.Println("  warning:", w)
	}
	if res.Incomplete {
		return exitCodeError{code: recovery.ExitIncomplete, msg: "the data was written, but finishing the disk failed (see the warnings above): it may not start yet"}
	}
	return nil
}

// cloneSourceDiskWarning is printed before a clone while a disk with the
// source disk's ID (usually the source itself) is in this computer: Windows
// keeps the clone offline then (#61).
func cloneSourceDiskWarning(n int) string {
	return fmt.Sprintf("warning: disk %d has the same disk ID as the source disk (it probably is that disk). While both disks are in this computer, Windows keeps the clone offline: larger partitions are not extended, and boot files and drivers for new hardware are not written. Use --keep-offline, remove the source disk after the clone, then extend the file system in Disk Management or run boot-repair.", n)
}

// diskModel is the model of a listed disk, empty when it is not listed.
func diskModel(disks []imaging.Disk, n int) string {
	for _, d := range disks {
		if d.Number == n {
			return strings.TrimSpace(d.Model)
		}
	}
	return ""
}
