// Package sysbackup backs up and restores whole Linux systems: all local
// file systems as files plus the disk layout (partitions, LVM, file system
// UUIDs, boot code), so the machine can be recreated on an empty disk or as
// a virtual machine. This is the approach of Relax-and-Recover: Linux has
// no built-in snapshot of a running disk, but a file backup of each file
// system is consistent per file and the layout makes it bootable again.
package sysbackup

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/max-zit/backupzit/internal/repo"
)

// Supported file systems; others (network, pseudo) are not part of a system
// backup.
var localFS = map[string]bool{"ext2": true, "ext3": true, "ext4": true, "xfs": true, "vfat": true, "btrfs": true}

// Bios boot partition (GRUB core image on GPT disks).
const biosBootType = "21686148-6449-6e6f-744e-656564454649"

var command = func(ctx context.Context, name string, args ...string) ([]byte, error) {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...) // #nosec G204 -- fixed program; arguments are separate values, no shell
	cmd.Env = cLocale(os.Environ())                // output is parsed: untranslated (review R1-3)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// Capture records the layout of the disks that hold the mounted local file
// systems and returns the mount points to back up (in order).
func Capture(ctx context.Context, r *repo.Repository) (*repo.SystemLayout, []string, error) {
	// Ask only for the columns this lsblk knows (#123); a failed --help asks
	// for all of them as before.
	help, _ := command(ctx, "lsblk", "--help")
	// An automatically mounted EFI partition shows as mounted once somebody
	// has looked into it.
	for _, d := range []string{"/boot/efi", "/efi", "/boot"} {
		_, _ = os.ReadDir(d)
	}
	out, err := command(ctx, "lsblk", "-J", "-b", "-o", strings.Join(lsblkColumns(help), ","))
	if err != nil {
		return nil, nil, err
	}
	devices, err := parseLsblk(out)
	if err != nil {
		return nil, nil, err
	}
	host, _ := os.Hostname()
	lay := &repo.SystemLayout{OS: osName(), Hostname: host, Arch: runtime.GOARCH}
	if _, err := os.Stat("/sys/firmware/efi"); err == nil {
		lay.UEFI = true
	}
	if k, err := command(ctx, "uname", "-r"); err == nil {
		lay.Kernel = strings.TrimSpace(string(k))
	}
	if b, err := os.ReadFile("/etc/fstab"); err == nil {
		lay.Fstab = string(b)
	}

	var paths, inTree []string
	vgs := map[string]bool{}
	for _, disk := range devices {
		if disk.Type != "disk" || !holdsSystem(disk) {
			continue
		}
		sd := repo.SystemDisk{Name: disk.Name, Model: strings.TrimSpace(disk.Model), Size: disk.Size, SectorSize: max(disk.LogSec, 512),
			Table: disk.PTType, ID: disk.PTUUID}
		if sd.Table != "gpt" && sd.Table != "dos" {
			return nil, nil, fmt.Errorf("disk %s: partition table %q is not supported (GPT or MBR needed)", disk.Name, disk.PTType)
		}
		if head, err := readBlocks(disk.Path, 0, 1<<20); err == nil {
			if sd.Head, _, err = r.SaveBlob(ctx, repo.DataBlob, head); err != nil {
				return nil, nil, err
			}
		} else {
			return nil, nil, fmt.Errorf("read the start of %s: %w", disk.Path, err)
		}
		for _, part := range disk.Children {
			if part.Type != "part" {
				continue
			}
			sp, err := partitionInfo(part)
			if err != nil {
				return nil, nil, err
			}
			switch {
			case localFS[part.FSType] && len(part.mounts()) > 0:
				sp.Content = "fs"
				fs := fsInfo(ctx, part, part.Name)
				lay.FileSystems = append(lay.FileSystems, fs)
			case part.FSType == "swap":
				sp.Content = "swap"
				lay.Swap = append(lay.Swap, repo.SystemFS{Device: part.Name, Type: "swap", UUID: part.UUID, Label: part.Label, Size: part.Size})
			case part.FSType == "LVM2_member":
				sp.Content = "lvm"
				sp.PVUUID = part.UUID
				for _, lv := range part.Children {
					// Thin, cached and RAID volumes lie deeper in the tree, below
					// their hidden parts. They cannot be created again from the
					// layout; their files are backed up like any other.
					for _, d := range mountedBelow(lv) {
						for _, m := range d.mounts() {
							if m == "/" {
								problem(lay, "the root file system is on a thin, cached or RAID logical volume (%s): this backup holds its files, but the machine cannot be recreated from it", d.Path)
							} else {
								problem(lay, "%s is on a thin, cached or RAID logical volume (%s): a restore of the machine puts its files into the file system above it", m, d.Path)
								if !slices.Contains(inTree, m) {
									inTree = append(inTree, m)
								}
							}
						}
					}
					vg, lvName := lvNames(ctx, lv.Path)
					if vg == "" {
						continue
					}
					sp.VG = vg
					vgs[vg] = true
					dev := vg + "/" + lvName
					switch {
					case localFS[lv.FSType] && len(lv.mounts()) > 0:
						lay.FileSystems = append(lay.FileSystems, fsInfo(ctx, lv, dev))
					case lv.FSType == "swap":
						lay.Swap = append(lay.Swap, repo.SystemFS{Device: dev, Type: "swap", UUID: lv.UUID, Label: lv.Label, Size: lv.Size})
					}
				}
				if sp.VG == "" { // no volume on it: it belongs to its group all the same
					if out, err := command(ctx, "pvs", "--noheadings", "-o", "vg_name", part.Path); err == nil {
						if vg := strings.TrimSpace(string(out)); lvmName(vg) {
							sp.VG = vg
						}
					}
				}
			case strings.EqualFold(part.PartType, biosBootType) || (part.FSType == "" && part.Size <= 16<<20):
				// BIOS boot partition (GRUB core) or other small raw area.
				sp.Content = "raw"
				if strings.EqualFold(part.PartType, biosBootType) {
					sp.Content = "bios_grub"
				}
				data, err := readBlocks(part.Path, 0, part.Size)
				if err != nil {
					return nil, nil, fmt.Errorf("read %s: %w", part.Path, err)
				}
				for off := 0; off < len(data); off += 1 << 20 {
					id, _, err := r.SaveBlob(ctx, repo.DataBlob, data[off:min(off+1<<20, len(data))])
					if err != nil {
						return nil, nil, err
					}
					sp.Raw = append(sp.Raw, id)
				}
			case part.FSType == "crypto_LUKS":
				return nil, nil, fmt.Errorf("%s is encrypted (LUKS); encrypted system disks are not supported yet", part.Path)
			case part.FSType == "linux_raid_member":
				return nil, nil, fmt.Errorf("%s is part of a software RAID; RAID systems are not supported yet", part.Path)
			}
			if sd.Table == "dos" && sp.Number > 4 {
				problem(lay, "%s is a logical partition: MBR disks with logical partitions cannot be recreated yet; the files are in the backup", part.Path)
			}
			sd.Partitions = append(sd.Partitions, sp)
		}
		lay.Disks = append(lay.Disks, sd)
	}
	// A volume on two partitions is listed below each of them.
	lay.FileSystems, lay.Swap = uniqueFS(lay.FileSystems), uniqueFS(lay.Swap)
	if len(lay.FileSystems) == 0 {
		return nil, nil, fmt.Errorf("no local file systems found")
	}
	if lay.UEFI && !hasESP(lay) {
		problem(lay, "the EFI system partition is not mounted (/boot/efi, /efi or /boot), so the boot loader is not in this backup; mount it, or a restored machine does not start")
	}
	for vg := range vgs {
		cfg, err := vgConfig(ctx, vg)
		if err != nil {
			return nil, nil, err
		}
		lay.VGs = append(lay.VGs, repo.SystemVG{Name: vg, Config: cfg})
		var parts []repo.SystemPartition
		for _, d := range lay.Disks {
			parts = append(parts, d.Partitions...)
		}
		if n, err := missingVolumes(lay.VGs[len(lay.VGs)-1], parts); err != nil {
			problem(lay, "the metadata of the volume group %s is not understood (%v), so it cannot be created again; the files are in the backup", vg, err)
		} else if n > 0 {
			problem(lay, "the volume group %s also uses a disk or partition that is not in the disk layout, so it cannot be created again; the files are in the backup", vg)
		}
	}
	sort.Slice(lay.VGs, func(i, j int) bool { return lay.VGs[i].Name < lay.VGs[j].Name })
	sort.SliceStable(lay.FileSystems, func(i, j int) bool { return len(lay.FileSystems[i].MountPoint) < len(lay.FileSystems[j].MountPoint) })
	for _, fs := range lay.FileSystems {
		if fs.Type == "btrfs" {
			return nil, nil, fmt.Errorf("%s is btrfs; btrfs systems are not supported yet", fs.MountPoint)
		}
		paths = append(paths, fs.MountPoint)
	}
	return lay, append(paths, inTree...), nil
}

// mountedBelow are the mounted local file systems below d in the tree of
// lsblk, not d itself; each once (a volume shows below each of its parts).
func mountedBelow(d lsblkDev) []lsblkDev {
	var out []lsblkDev
	seen := map[string]bool{}
	var walk func([]lsblkDev)
	walk = func(list []lsblkDev) {
		for _, c := range list {
			if localFS[c.FSType] && len(c.mounts()) > 0 && !seen[c.Path] {
				seen[c.Path] = true
				out = append(out, c)
			}
			walk(c.Children)
		}
	}
	walk(d.Children)
	return out
}

// holdsSystem reports whether a disk carries a mounted local file system
// (directly or through LVM).
func holdsSystem(d lsblkDev) bool {
	if localFS[d.FSType] && len(d.mounts()) > 0 {
		return true
	}
	for _, c := range d.Children {
		if holdsSystem(c) {
			return true
		}
	}
	return false
}

func partitionInfo(p lsblkDev) (repo.SystemPartition, error) {
	sys := filepath.Join("/sys/class/block", p.Name)
	num, err := readInt(filepath.Join(sys, "partition"))
	if err != nil {
		return repo.SystemPartition{}, fmt.Errorf("partition number of %s: %w", p.Name, err)
	}
	start, err := readInt(filepath.Join(sys, "start"))
	if err != nil {
		return repo.SystemPartition{}, fmt.Errorf("start of %s: %w", p.Name, err)
	}
	return repo.SystemPartition{Number: int(num), Start: uint64(start) * 512, Size: p.Size, Type: strings.ToLower(p.PartType), // #nosec G115 -- disk sizes are below 2^63
		UUID: strings.ToLower(p.PartUUID), Name: p.PartLabel, Flags: p.PartFlags}, nil
}

func readInt(p string) (int64, error) {
	b, err := os.ReadFile(p) // #nosec G304 -- system files read for the backup or written to the restored system
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
}

func readBlocks(dev string, off int64, n uint64) ([]byte, error) {
	f, err := os.Open(dev) // #nosec G304 -- system files read for the backup or written to the restored system
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, n)
	k, err := f.ReadAt(buf, off)
	if err != nil && err != io.EOF {
		return nil, err
	}
	return buf[:k], nil
}

// fsInfo describes a mounted file system and how to recreate it.
func fsInfo(ctx context.Context, d lsblkDev, dev string) repo.SystemFS {
	m := d.mounts()
	sort.Slice(m, func(i, j int) bool { return len(m[i]) < len(m[j]) })
	fs := repo.SystemFS{Device: dev, Type: d.FSType, UUID: d.UUID, Label: d.Label, MountPoint: m[0], Size: d.Size, Used: d.FSUsed}
	switch d.FSType {
	case "ext2", "ext3", "ext4":
		if out, err := command(ctx, "tune2fs", "-l", d.Path); err == nil {
			var feats []string
			sc := bufio.NewScanner(bytes.NewReader(out))
			for sc.Scan() {
				k, v, ok := strings.Cut(sc.Text(), ":")
				if !ok {
					continue
				}
				v = strings.TrimSpace(v)
				switch strings.TrimSpace(k) {
				case "Filesystem features":
					for _, f := range strings.Fields(v) {
						switch f {
						case "needs_recovery", "orphan_present", "recover", "snapshot_bitmap", "mmp":
							continue
						}
						feats = append(feats, f)
					}
				case "Block size":
					fs.MkfsArgs = append(fs.MkfsArgs, "-b", v)
				case "Inode size":
					fs.MkfsArgs = append(fs.MkfsArgs, "-I", v)
				}
			}
			if len(feats) > 0 {
				fs.MkfsArgs = append(fs.MkfsArgs, "-O", "none,"+strings.Join(feats, ","))
			}
		}
	case "vfat":
		ver := d.FSVer
		if ver == "" { // lsblk before 2.36 has no FSVER column (#123)
			if out, err := command(ctx, "blkid", "-o", "value", "-s", "VERSION", d.Path); err == nil {
				ver = strings.TrimSpace(string(out))
			}
		}
		switch ver {
		case "FAT12":
			fs.MkfsArgs = []string{"-F", "12"}
		case "FAT16":
			fs.MkfsArgs = []string{"-F", "16"}
		default:
			fs.MkfsArgs = []string{"-F", "32"}
		}
	case "xfs":
		// Recreate with the on-disk features of the original so older
		// kernels and boot loaders can read it.
		if out, err := command(ctx, "xfs_info", m[0]); err == nil {
			s := string(out)
			var opts []string
			for _, f := range []string{"crc", "finobt", "rmapbt", "reflink", "bigtime", "inobtcount"} {
				if v := xfsFlag(s, f); v != "" {
					opts = append(opts, f+"="+v)
				}
			}
			if len(opts) > 0 {
				fs.MkfsArgs = []string{"-m", strings.Join(opts, ",")}
			}
		}
	}
	return fs
}

func xfsFlag(info, name string) string {
	i := strings.Index(info, name+"=")
	if i < 0 {
		return ""
	}
	v := info[i+len(name)+1:]
	if j := strings.IndexAny(v, " ,\n"); j >= 0 {
		v = v[:j]
	}
	return v
}

func lvNames(ctx context.Context, path string) (vg, lv string) {
	out, err := command(ctx, "lvs", "--noheadings", "-o", "vg_name,lv_name", path)
	if err != nil {
		return "", ""
	}
	f := strings.Fields(string(out))
	if len(f) != 2 {
		return "", ""
	}
	return f[0], f[1]
}

func vgConfig(ctx context.Context, vg string) (string, error) {
	tmp, err := os.CreateTemp("", "bz-vg-*")
	if err != nil {
		return "", err
	}
	_ = tmp.Close()
	defer os.Remove(tmp.Name())
	if _, err := command(ctx, "vgcfgbackup", "-f", tmp.Name(), vg); err != nil {
		return "", err
	}
	b, err := os.ReadFile(tmp.Name())
	return string(b), err
}

func osName() string {
	b, err := os.ReadFile("/etc/os-release")
	if err != nil {
		return "Linux"
	}
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, "PRETTY_NAME="); ok {
			return strings.Trim(v, `"`)
		}
	}
	return "Linux"
}

// problem notes why the machine cannot be recreated completely.
func problem(lay *repo.SystemLayout, format string, args ...any) {
	s := fmt.Sprintf(format, args...)
	if !slices.Contains(lay.Problems, s) { // a volume shows below each of its parts
		lay.Problems = append(lay.Problems, s)
	}
}
