package sysbackup

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/max-zit/backupzit/internal/repo"
)

// checkLayout refuses a disk layout whose file systems could make the
// restore, which runs as root, write outside the restored disk or run
// mkfs with options a backup never records (S10): the layout is read from
// the backup, which whoever can write to the storage could change. Mount
// points must be clean absolute paths ("/", "/boot/efi"; no ".." that
// mounts a file system on a folder of the machine doing the restore), and
// the mkfs options must be those the capture records (block and inode size
// and features of ext2/3/4, the FAT size, xfs metadata features).
func checkLayout(lay *repo.SystemLayout) error {
	for _, fs := range lay.FileSystems {
		mp := fs.MountPoint
		if !strings.HasPrefix(mp, "/") || path.Clean(mp) != mp || strings.ContainsRune(mp, 0) {
			return fmt.Errorf("the backup's disk layout has an invalid mount point %q (damaged or changed backup)", mp)
		}
		if err := checkMkfsArgs(fs.Type, fs.MkfsArgs); err != nil {
			return fmt.Errorf("file system %s: %w", mp, err)
		}
	}
	parts := map[string]bool{} // also "cciss/c0d0p1" of old RAID controllers
	for _, d := range lay.Disks {
		for _, p := range d.Partitions {
			parts[partDevName(d.Name, p.Number)] = true
			if p.VG != "" && !lvmName(p.VG) {
				return fmt.Errorf("the backup's disk layout has an invalid volume group name %q (damaged or changed backup)", p.VG)
			}
		}
	}
	for _, fs := range append(slices.Clone(lay.FileSystems), lay.Swap...) {
		if _, _, ok := splitLV(fs.Device); strings.Contains(fs.Device, "/") && !ok && !parts[fs.Device] {
			return fmt.Errorf("the backup's disk layout has an invalid device name %q (damaged or changed backup)", fs.Device)
		}
	}
	for _, sw := range lay.Swap {
		if len(sw.MkfsArgs) > 0 {
			return fmt.Errorf("swap %s: unexpected mkfs options %q in the backup (damaged or changed backup)", sw.Device, sw.MkfsArgs)
		}
	}
	return nil
}

// lvmName tells whether s can be the name of a volume group or logical volume:
// the characters LVM allows, so no path and no option.
func lvmName(s string) bool { return lvmNameRe.MatchString(s) && s != "." && s != ".." }

var lvmNameRe = regexp.MustCompile(`^[a-zA-Z0-9+_.][a-zA-Z0-9+_.-]*$`)

// splitLV splits the "vg/lv" of a layout.
func splitLV(device string) (vg, lv string, ok bool) {
	vg, lv, ok = strings.Cut(device, "/")
	return vg, lv, ok && lvmName(vg) && lvmName(lv)
}

// partDevName returns the kernel name of partition n of disk.
func partDevName(disk string, n int) string {
	if disk != "" && disk[len(disk)-1] >= '0' && disk[len(disk)-1] <= '9' {
		return fmt.Sprintf("%sp%d", disk, n) // nvme0n1p1, loop0p1, mmcblk0p1
	}
	return fmt.Sprintf("%s%d", disk, n)
}

var (
	mkfsNumber     = regexp.MustCompile(`^[0-9]{1,6}$`)
	ext4Features   = regexp.MustCompile(`^[a-z0-9_^]+(,[a-z0-9_^]+)*$`)
	xfsMetaOptions = regexp.MustCompile(`^[a-z]+=[0-9]+$`)
	xfsMetaNames   = []string{"crc", "finobt", "rmapbt", "reflink", "bigtime", "inobtcount"}
)

// checkMkfsArgs allows the options the capture records for the type, each
// as an option and its value.
func checkMkfsArgs(typ string, args []string) error {
	bad := func() error {
		return fmt.Errorf("unexpected mkfs options %q in the backup (damaged or changed backup)", args)
	}
	if len(args)%2 != 0 {
		return bad()
	}
	for i := 0; i < len(args); i += 2 {
		opt, val := args[i], args[i+1]
		ok := false
		switch typ {
		case "ext2", "ext3", "ext4":
			switch opt {
			case "-b", "-I":
				ok = mkfsNumber.MatchString(val)
			case "-O":
				ok = ext4Features.MatchString(val)
			}
		case "vfat":
			ok = opt == "-F" && (val == "12" || val == "16" || val == "32")
		case "xfs":
			if opt == "-m" {
				ok = true
				for _, o := range strings.Split(val, ",") {
					name, _, _ := strings.Cut(o, "=")
					if !xfsMetaOptions.MatchString(o) || !slices.Contains(xfsMetaNames, name) {
						ok = false
					}
				}
			}
		}
		if !ok {
			return bad()
		}
	}
	return nil
}

// checkSectors refuses partitions that cannot be created on a disk with
// logical sectors of sector bytes (4096 on some disks).
func checkSectors(table string, parts map[int]repo.SystemPartition, sizes map[int]uint64, sector uint64) error {
	for n, p := range parts {
		if table != "gpt" && n > 4 {
			return errors.New("MBR disks with logical partitions are not supported yet")
		}
		if p.Start%sector != 0 || sizes[n]%sector != 0 {
			return fmt.Errorf("partition %d does not fit the sectors of the target (%d bytes): the system was on a disk with smaller sectors; choose such a disk", n, sector)
		}
	}
	return nil
}

// hasESP tells whether the layout holds a mounted EFI system partition.
func hasESP(lay *repo.SystemLayout) bool {
	return slices.ContainsFunc(lay.FileSystems, func(f repo.SystemFS) bool {
		return f.Type == "vfat" && (f.MountPoint == "/boot/efi" || f.MountPoint == "/efi" || f.MountPoint == "/boot")
	})
}

// hasRoot tells whether the layout can recreate the root file system.
func hasRoot(lay *repo.SystemLayout) bool {
	return slices.ContainsFunc(lay.FileSystems, func(f repo.SystemFS) bool { return f.MountPoint == "/" })
}
