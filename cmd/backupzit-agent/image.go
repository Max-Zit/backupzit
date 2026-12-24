package main

import (
	"context"
	"errors"
	"time"

	"encoding/json"
	"flag"
	"fmt"
	"github.com/max-zit/backupzit/internal/repo"
	"os"
	"path/filepath"
	"strings"

	"github.com/max-zit/backupzit/internal/imaging"
	"github.com/max-zit/backupzit/internal/recovery"
)

func cmdDisks(args []string) error {
	fs := flag.NewFlagSet("disks", flag.ExitOnError)
	asJSON := fs.Bool("json", false, "print JSON")
	_ = fs.Parse(args)
	disks, err := imaging.ListDisks()
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(disks)
	}
	for _, d := range disks {
		sys := ""
		if d.System {
			sys = "  [system disk]"
		}
		fmt.Printf("Disk %d: %s, %s, %s, sector %d%s\n", d.Number, strings.TrimSpace(d.Model), humanBytes(d.Size), diskStyleText(d.Style), d.SectorSize, sys)
		for _, p := range d.Partitions {
			fmt.Printf("  %d  %10s  at %-12d %s\n", p.Number, humanBytes(p.Length), p.Offset, p.Describe())
		}
	}
	return nil
}

func parseInts(s string) ([]int, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	var out []int
	for _, f := range strings.Split(s, ",") {
		var n int
		if _, err := fmt.Sscanf(strings.TrimSpace(f), "%d", &n); err != nil {
			return nil, fmt.Errorf("invalid number %q", f)
		}
		out = append(out, n)
	}
	return out, nil
}

func progressPrinter(verb string) func(done, total uint64) {
	last := time.Now()
	return func(done, total uint64) {
		if time.Since(last) > 3*time.Second || done == total {
			last = time.Now()
			pct := 100.0
			if total > 0 {
				pct = float64(done) * 100 / float64(total)
			}
			fmt.Printf("  %s %5.1f%%  %s / %s\n", verb, pct, humanBytes(done), humanBytes(total))
		}
	}
}

func cmdImageBackup(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("image-backup", flag.ExitOnError)
	rf := addRepoFlags(fs)
	disk := fs.Int("disk", -1, "disk number to image (see: backupzit-agent disks)")
	parts := fs.String("partitions", "", "comma-separated partition numbers (default: all)")
	noVSS := fs.Bool("no-vss", false, "read volumes live instead of from VSS snapshots")
	allDisks := fs.Bool("all-disks", false, "image every internal disk (not USB/SD disks or mounted VHDs) into one snapshot")
	_ = fs.Parse(args)
	if *allDisks {
		*disk = imaging.AllDisks
	} else if *disk < 0 {
		fs.Usage()
		return errors.New("--disk or --all-disks is required")
	}
	sel, err := parseInts(*parts)
	if err != nil {
		return err
	}
	r, err := rf.open(ctx)
	if err != nil {
		return err
	}
	defer r.Close()
	unlock, err := lockShared(ctx, rf, r, false)
	if err != nil {
		return err
	}
	defer unlock()
	sn, err := imaging.Backup(ctx, r, imaging.BackupOptions{
		Disk: *disk, Partitions: sel, VSS: !*noVSS, Version: version, Progress: progressPrinter("imaged"),
	})
	if err != nil {
		return err
	}
	fmt.Printf("image snapshot %s saved\n", sn.ID.Short())
	if _, err := r.KeepImmutable(ctx, sn); err != nil {
		return fmt.Errorf("extend immutability: %w", err)
	}
	for _, img := range sn.Images {
		printImage(img)
	}
	st := sn.Stats
	fmt.Printf("  data: %s read, %s new (%s stored), %s\n", humanBytes(st.BytesRead), humanBytes(st.BytesAdded), humanBytes(st.BytesStored), st.Duration.Round(time.Second))
	if len(st.Errors) > 0 {
		for _, e := range st.Errors {
			fmt.Println("  warning:", e)
		}
		return fmt.Errorf("image backup finished with %d warnings", len(st.Errors))
	}
	return nil
}

func printImage(img repo.DiskImage) {
	fmt.Printf("  disk %d: %s, %s, %s\n", img.Number, img.Model, humanBytes(img.Size), strings.ToUpper(img.Style))
	for _, p := range img.Partitions {
		state := "layout only"
		if p.Included {
			state = fmt.Sprintf("%s, %s, %s stored", p.Source, p.Method, humanBytes(p.StoredBytes))
			if p.UnreadableBytes > 0 {
				state += fmt.Sprintf(", %s UNREADABLE (bad sectors, stored as zeros)", humanBytes(p.UnreadableBytes))
			}
		}
		label := strings.Join(p.MountPoints, " ")
		if p.Label != "" {
			label += fmt.Sprintf(" %q", p.Label)
		}
		fmt.Printf("    %d %10s %-6s %-20s %s\n", p.Number, humanBytes(p.Length), p.FileSystem, strings.TrimSpace(label), state)
	}
}

func cmdImageRestore(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("image-restore", flag.ExitOnError)
	rf := addRepoFlags(fs)
	target := fs.Int("target-disk", -1, "disk number to overwrite")
	confirm := fs.Bool("yes-erase-target", false, "confirm that all data on the target disk will be destroyed")
	keepOffline := fs.Bool("keep-offline", false, "leave the target disk offline (when the source disk is in the same machine)")
	srcDisk := fs.Int("source-disk", -1, "for a backup of several disks: the number of the backed up disk to restore")
	parts := fs.String("partitions", "", "restore only these partitions, e.g. 1,3 (the others are created empty)")
	verify := fs.Bool("verify", false, "read and check every block of the snapshot before writing to the disk")
	fit := fs.Bool("fit", false, "fit the partitions to the target disk (the large partitions take up the space; see image-layout)")
	resize := fs.String("resize", "", "with --fit: set partition sizes, e.g. 3=200G")
	drop := fs.Bool("drop-others", false, "with --fit and --partitions: leave the other partitions out")
	style := fs.String("style", "", "convert the partition table: gpt (UEFI) or mbr (BIOS); implies --fit")
	delta := fs.String("delta", "auto", "write only blocks the target disk does not already hold: auto (probe the target first), on or off")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: backupzit-agent image-restore [options] <snapshot-id|latest>")
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)
	if fs.NArg() != 1 || *target < 0 {
		fs.Usage()
		return errors.New("snapshot and --target-disk are required")
	}
	sel, err := parsePartitionList(*parts)
	if err != nil {
		return err
	}
	if !*confirm {
		return fmt.Errorf("this erases disk %d completely; add --yes-erase-target to continue", *target)
	}
	r, err := rf.open(ctx)
	if err != nil {
		return err
	}
	defer r.Close()
	sn, err := r.LoadSnapshot(ctx, fs.Arg(0))
	if err != nil {
		return err
	}
	if len(sn.Images) == 0 {
		return fmt.Errorf("snapshot %s is not an image backup", sn.ID.Short())
	}
	idx, err := imageIndex(sn, *srcDisk)
	if err != nil {
		return err
	}
	job := recovery.Job{Snapshot: sn, Image: idx, Partitions: sel, TargetDisk: *target, KeepOffline: *keepOffline, Verify: *verify}
	if dm, err := imaging.ParseDeltaMode(*delta); err != nil {
		return err
	} else {
		job.Delta = dm
	}
	disks, err := imaging.ListDisks()
	if err != nil {
		return err
	}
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
		img := &sn.Images[idx]
		limits := imaging.ImageLimits(ctx, r, img)
		lo := imaging.LayoutOptions{Restore: sel, DropOthers: *drop, Style: strings.ToLower(*style)}
		if lo.Style != "" {
			for i := range img.Partitions {
				if imaging.HasWindows(ctx, r, &img.Partitions[i]) {
					lo.WindowsPartition = img.Partitions[i].Number
				}
			}
		}
		l, err := imaging.SuggestLayout(img, size, limits, lo)
		if err != nil {
			return err
		}
		for n, s := range sizes {
			if err := l.Resize(n, s); err != nil {
				return err
			}
		}
		if err := l.Validate(img, limits); err != nil {
			return err
		}
		needed, _ := imaging.NeededDiskSize(img, limits, lo)
		printImageLayout(os.Stdout, img, limits, l, size, needed)
		job.Layout, job.Partitions = l, nil
	}
	job.Protect = append([]string{rf.location}, recovery.BootMediumPaths()...)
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
		fmt.Println(sourceDiskWarning(n))
	}
	fmt.Printf("restoring disk %d of image %s from %s to disk %d\n", sn.Images[idx].Number, sn.ID.Short(), sn.Time.Local().Format("2006-01-02 15:04:05"), *target)
	verified, written, scanned := progressPrinter("verified"), progressPrinter("written"), progressPrinter("scanned")
	progress := func(phase string, done, total uint64) {
		switch phase {
		case "verify":
			verified(done, total)
		case "scan":
			scanned(done, total)
		case "write":
			written(done, total)
		}
	}
	log := recovery.NewLogger(nil, func(s string) { fmt.Println(" ", s) })
	res, err := recovery.Run(ctx, &recovery.Session{Repo: r}, job, progress, log)
	if err != nil {
		return err
	}
	st := res.Restore
	fmt.Printf("restored %d partitions, %s written in %s\n", st.Partitions, humanBytes(st.BytesWritten), st.Duration.Round(time.Second))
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

// sourceDiskWarning is printed before a whole-disk restore while disk n,
// which has the disk ID the restored disk gets (usually the backed up disk),
// is in this computer: Windows keeps the copy offline then (#61).
func sourceDiskWarning(n int) string {
	return fmt.Sprintf("warning: disk %d has the same disk ID as the backed up disk (it probably is that disk). While both disks are in this computer, Windows keeps the restored disk offline: larger partitions are not extended, and boot files and drivers for new hardware are not written. Use --keep-offline, remove the old disk after the restore, then extend the file system in Disk Management or run boot-repair.", n)
}

// diskStyleText is the partition table of a listed disk; a disk without one
// (never initialized) says so instead of "RAW".
func diskStyleText(style string) string {
	if style == imaging.StyleRaw {
		return "not initialized"
	}
	return strings.ToUpper(style)
}

// openImageVolume loads snapshot ref and opens the NTFS volume of partition part.
func openImageVolume(ctx context.Context, r *repo.Repository, ref string, disk, part int) (*repo.Snapshot, *repo.PartitionImage, *imaging.Volume, error) {
	sn, err := r.LoadSnapshot(ctx, ref)
	if err != nil {
		return nil, nil, nil, err
	}
	idx, err := imageIndex(sn, disk)
	if err != nil {
		return nil, nil, nil, err
	}
	for i := range sn.Images[idx].Partitions {
		p := &sn.Images[idx].Partitions[i]
		if p.Number == part {
			if p.UnreadableBytes > 0 {
				fmt.Fprintf(os.Stderr, "warning: partition %d has %s the disk could not read when it was backed up (stored as zeros): files there may be damaged\n", p.Number, humanBytes(p.UnreadableBytes))
			}
			v, err := imaging.OpenVolume(ctx, r, p)
			return sn, p, v, err
		}
	}
	return nil, nil, nil, fmt.Errorf("image has no partition %d", part)
}

func cmdImageLs(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("image-ls", flag.ExitOnError)
	rf := addRepoFlags(fs)
	part := fs.Int("partition", -1, "partition number")
	disk := fs.Int("disk", -1, "for a backup of several disks: the number of the backed up disk")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, `Usage: backupzit-agent image-ls [options] --partition N <snapshot|latest> [\path]`)
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)
	if fs.NArg() < 1 || *part < 0 {
		fs.Usage()
		return errors.New("snapshot and --partition are required")
	}
	r, err := rf.open(ctx)
	if err != nil {
		return err
	}
	defer r.Close()
	_, _, v, err := openImageVolume(ctx, r, fs.Arg(0), *disk, *part)
	if err != nil {
		return err
	}
	dir := `\`
	if fs.NArg() > 1 {
		dir = fs.Arg(1)
	}
	entries, err := v.List(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		kind := "f"
		size := humanBytes(uint64(e.Size)) // #nosec G115 -- sizes for display, not negative
		if e.IsDir {
			kind, size = "d", ""
		}
		fmt.Printf("%s %10s  %s  %s\n", kind, size, e.ModTime.Local().Format("2006-01-02 15:04"), e.Name)
	}
	return nil
}

func cmdImageExtract(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("image-extract", flag.ExitOnError)
	rf := addRepoFlags(fs)
	part := fs.Int("partition", -1, "partition number")
	disk := fs.Int("disk", -1, "for a backup of several disks: the number of the backed up disk")
	target := fs.String("target", "", "folder to restore into (the path inside the partition is recreated below it)")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, `Usage: backupzit-agent image-extract [options] --partition N --target DIR <snapshot|latest> \path [\path...]`)
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)
	if fs.NArg() < 2 || *part < 0 || *target == "" {
		fs.Usage()
		return errors.New("snapshot, paths, --partition and --target are required")
	}
	r, err := rf.open(ctx)
	if err != nil {
		return err
	}
	defer r.Close()
	unlock, err := lockShared(ctx, rf, r, true)
	if err != nil {
		return err
	}
	defer unlock()
	_, _, v, err := openImageVolume(ctx, r, fs.Arg(0), *disk, *part)
	if err != nil {
		return err
	}
	dest := func(p string) string {
		return filepath.Join(*target, filepath.FromSlash(strings.ReplaceAll(p, `\`, "/")))
	}
	note, err := v.CheckSpace(ctx, fs.Args()[1:], dest)
	if note != "" {
		fmt.Println(note)
	}
	if err != nil {
		return err
	}
	st, err := v.ExtractBelow(ctx, fs.Args()[1:], *target, dest, nil)
	if err != nil {
		return err
	}
	fmt.Printf("extracted %d files, %d folders, %s in %s\n", st.Files, st.Dirs, humanBytes(st.Bytes), st.Duration.Round(time.Millisecond))
	for _, e := range st.Errors {
		fmt.Println("  error:", e)
	}
	if len(st.Errors) > 0 {
		return fmt.Errorf("%d errors", len(st.Errors))
	}
	return nil
}

// cmdPrepareHardware prepares an already restored Windows disk for
// different hardware (the same step as "Restore to different hardware").
func cmdPrepareHardware(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("prepare-hardware", flag.ExitOnError)
	disk := fs.Int("disk", -1, "disk number with the restored Windows (see: backupzit-agent disks)")
	var drivers multiFlag
	fs.Var(&drivers, "drivers", "folder with drivers (.inf) to add (repeatable)")
	_ = fs.Parse(args)
	if *disk < 0 {
		fs.Usage()
		return errors.New("--disk is required")
	}
	dirs := append(imaging.RecoveryDriverDirs(), drivers...)
	rep, err := imaging.PrepareForNewHardware(ctx, imaging.DiskRef{Number: *disk}, dirs, func(s string) { fmt.Println(" ", s) })
	if err != nil {
		return err
	}
	fmt.Printf("Windows on %s: %d disk controller drivers enabled (%s), %d drivers added, boot files rebuilt: %v (firmware %s, boot files for %s)\n",
		rep.WindowsVolume, len(rep.DriversEnabled), strings.Join(rep.DriversEnabled, " "), rep.DriversAdded, rep.BootRebuilt, rep.Firmware, rep.BootFiles)
	for _, w := range rep.Warnings {
		fmt.Println("  warning:", w)
	}
	return nil
}

// imageIndex finds the backed up disk number disk in sn (-1: the only disk
// of a single-disk backup).
func imageIndex(sn *repo.Snapshot, disk int) (int, error) {
	if len(sn.Images) == 0 {
		return 0, fmt.Errorf("snapshot %s is not an image backup", sn.ID.Short())
	}
	if disk < 0 {
		if len(sn.Images) > 1 {
			nums := make([]string, len(sn.Images))
			for i, img := range sn.Images {
				nums[i] = fmt.Sprint(img.Number)
			}
			return 0, fmt.Errorf("snapshot %s holds disks %s; choose one with --source-disk (restore) or --disk (ls, extract)", sn.ID.Short(), strings.Join(nums, ", "))
		}
		return 0, nil
	}
	for i, img := range sn.Images {
		if img.Number == disk {
			return i, nil
		}
	}
	return 0, fmt.Errorf("snapshot %s has no disk %d", sn.ID.Short(), disk)
}
