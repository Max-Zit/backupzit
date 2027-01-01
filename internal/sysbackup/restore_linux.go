package sysbackup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/restorer"
)

// RestoreOptions control a system restore.
type RestoreOptions struct {
	// Target is the disk to overwrite: a block device (/dev/sdb), a logical
	// volume or a disk image file. Everything on it is lost.
	Target string
	// Disk selects the source disk by name (default: the disk with /).
	Disk string
	// NewHardware adapts the restored system to a different machine: network
	// settings bound to the old MAC addresses are changed to match any
	// wired interface, and the initramfs of dracut systems is rebuilt.
	NewHardware bool
	// DisableAgent keeps the BackupZit agent of the restored system from
	// starting with the identity of the original machine (for copies that
	// run next to it); it can be enrolled as a new machine.
	DisableAgent bool
	// RebuildInitramfs regenerates the initramfs with all drivers (dracut
	// --no-hostonly), needed when moving a RHEL-like system to different
	// hardware.
	RebuildInitramfs bool
	Log              func(string)
	Progress         func(path string, s *restorer.Stats)
}

// RestoreResult describes the restored system.
type RestoreResult struct {
	Target      string   `json:"target"`
	Partitions  int      `json:"partitions"`
	FileSystems []string `json:"file_systems"`
	Files       uint64   `json:"files"`
	Bytes       uint64   `json:"bytes"`
	Boot        string   `json:"boot"`
	Notes       []string `json:"notes,omitempty"`
	Errors      []string `json:"errors,omitempty"`
}

type restoreJob struct {
	ctx    context.Context
	r      *repo.Repository
	sn     *repo.Snapshot
	lay    *repo.SystemLayout
	disk   *repo.SystemDisk
	opts   RestoreOptions
	res    *RestoreResult
	dev    string // whole-disk device used for partitioning
	loop   string // loop device we attached ("" if none)
	tmp    string // private folder around mnt
	mnt    string
	mounts []string // mounted paths, in mount order
	vgs    []string // activated volume groups
	parts  map[int]repo.SystemPartition
	sector uint64         // logical sector size of the target
	sizes  map[int]uint64 // new partition sizes
}

func (j *restoreJob) log(format string, args ...any) {
	if j.opts.Log != nil {
		j.opts.Log(fmt.Sprintf(format, args...))
	}
}

// Restore recreates the system of sn on opts.Target.
func Restore(ctx context.Context, r *repo.Repository, sn *repo.Snapshot, opts RestoreOptions) (*RestoreResult, error) {
	if sn.System == nil {
		return nil, fmt.Errorf("snapshot %s is not a system backup", sn.ID.Short())
	}
	if os.Geteuid() != 0 {
		return nil, errors.New("a system restore must run as root")
	}
	if err := checkLayout(sn.System); err != nil { // before anything is written (S10)
		return nil, err
	}
	if !hasRoot(sn.System) {
		return nil, errors.New("the root file system is not in the disk layout of this backup (it was on a thin, cached or RAID logical volume), so the machine cannot be recreated; restore its files instead")
	}
	lay := *sn.System
	lay.FileSystems, lay.Swap = uniqueFS(lay.FileSystems), uniqueFS(lay.Swap)
	j := &restoreJob{ctx: ctx, r: r, sn: sn, lay: &lay, opts: opts, res: &RestoreResult{Target: opts.Target},
		parts: map[int]repo.SystemPartition{}, sizes: map[int]uint64{}}
	if err := j.pickDisk(); err != nil {
		return nil, err
	}
	defer j.cleanup()
	steps := []struct {
		name string
		fn   func() error
	}{
		{"check target", j.checkTarget},
		{"check volume groups", j.sameVG},
		{"release target", j.releaseTarget},
		{"partition", j.partition},
		{"boot code", j.bootCode},
		{"LVM", j.lvm},
		{"file systems", j.mkfs},
		{"mount", j.mount},
		{"files", j.files},
		{"boot loader", j.bootloader},
	}
	for _, s := range steps {
		if err := ctx.Err(); err != nil {
			return j.res, err
		}
		j.log("%s", s.name)
		if err := s.fn(); err != nil {
			return j.res, fmt.Errorf("%s: %w", s.name, err)
		}
	}
	return j.res, nil
}

// pickDisk selects the source disk; systems spread over several disks are
// not supported yet.
func (j *restoreJob) pickDisk() error {
	if len(j.lay.Disks) == 0 {
		return errors.New("the backup has no disk layout")
	}
	if j.opts.Disk != "" {
		for i := range j.lay.Disks {
			if j.lay.Disks[i].Name == j.opts.Disk {
				j.disk = &j.lay.Disks[i]
			}
		}
		if j.disk == nil {
			return fmt.Errorf("the backup has no disk %s", j.opts.Disk)
		}
	} else {
		if len(j.lay.Disks) > 1 {
			return fmt.Errorf("the system used %d disks; restoring systems spread over several disks is not supported yet", len(j.lay.Disks))
		}
		j.disk = &j.lay.Disks[0]
	}
	for _, p := range j.disk.Partitions {
		j.parts[p.Number] = p
		j.sizes[p.Number] = p.Size
	}
	if err := j.checkRootVolume(); err != nil {
		return err
	}
	return j.checkVGs()
}

// checkVGs refuses a restore, before anything is written, when a volume group
// has a physical volume that this restore does not make: LVM would not create
// the group. A physical volume without logical volumes has no group in backups
// before 0.85; the metadata of the group names it. Metadata that is not fully
// understood is refused too: LVM could read more physical volumes in it.
func (j *restoreJob) checkVGs() error {
	for _, vg := range j.lay.VGs {
		pvs, bad := physicalVolumes(vg)
		for _, pv := range pvs {
			for n, p := range j.parts {
				if p.Content == "lvm" && p.VG == "" && p.PVUUID == pv.id {
					p.VG = vg.Name
					j.parts[n] = p
				}
			}
		}
		var parts []repo.SystemPartition
		used := false
		for _, p := range j.parts {
			parts = append(parts, p)
			used = used || p.Content == "lvm" && p.VG == vg.Name
		}
		if used && bad != nil {
			return fmt.Errorf("the metadata of the volume group %s in this backup is not understood (%w), so it cannot be created again; nothing was written; restore the files instead", vg.Name, bad)
		}
		if n, _ := missingVolumes(vg, parts); used && n > 0 {
			return fmt.Errorf("the volume group %s also used another disk or partition (physical volumes: %d) that is not in this restore, so it cannot be created again; restore the files instead", vg.Name, n)
		}
	}
	return nil
}

// checkRootVolume refuses a restore, before anything is written, when the root
// file system is on a partition or logical volume that this restore does not make: its files
// would land on the machine that restores.
func (j *restoreJob) checkRootVolume() error {
	for _, fs := range j.lay.FileSystems {
		if fs.MountPoint != "/" || slices.ContainsFunc(j.disk.Partitions, func(p repo.SystemPartition) bool { return j.partName(p) == fs.Device }) {
			continue
		}
		vg, _, ok := splitLV(fs.Device)
		made := ok && slices.ContainsFunc(j.disk.Partitions, func(p repo.SystemPartition) bool { return p.Content == "lvm" && p.VG == vg }) &&
			slices.ContainsFunc(j.lay.VGs, func(v repo.SystemVG) bool { return v.Name == vg })
		if !made {
			return fmt.Errorf("the root file system (%s) is not on the disk %s of this backup", fs.Device, j.disk.Name)
		}
	}
	return nil
}

func (j *restoreJob) run(name string, args ...string) (string, error) {
	out, err := command(j.ctx, name, args...)
	return string(out), err
}

// note adds a remark to the result.
func (j *restoreJob) note(format string, args ...any) {
	j.res.Notes = append(j.res.Notes, fmt.Sprintf(format, args...))
}

// sameVG looks for a volume group of the backup that this machine has too, on
// another disk than the target: LVM cannot have two of one name. It is asked
// before anything is erased (#218: a Proxmox VE host is always "pve"). The same
// goes for a physical volume with the ID of one in the backup: the commands of
// the restore see only the target (lvmOnly) and would make a second one.
func (j *restoreJob) sameVG() error {
	used, ids := map[string]bool{}, map[string]bool{}
	for _, p := range j.parts {
		if p.Content == "lvm" && p.VG != "" {
			used[p.VG], ids[p.PVUUID] = true, true
		}
	}
	if len(used) == 0 {
		return nil
	}
	out, err := j.run("pvs", "--noheadings", "--separator", "|", "-o", "pv_name,vg_name,pv_uuid")
	if err != nil {
		return nil // looked at again before the volume group is made
	}
	for _, l := range strings.Split(out, "\n") {
		pv, rest, _ := strings.Cut(strings.TrimSpace(l), "|")
		vg, id, _ := strings.Cut(rest, "|")
		if onDisk(pv, j.dev) {
			continue
		}
		if used[vg] {
			return errSameVG(vg)
		}
		if id != "" && ids[id] {
			return fmt.Errorf("%s of this machine has the same LVM ID as a physical volume in the backup (a copy of that disk?); restore on another machine, or boot an empty machine or VM from the Linux recovery ISO and restore there", pv)
		}
	}
	return nil
}

// onDisk tells whether dev is the disk or one of its partitions, by the names
// given or by those behind the links (/dev/disk/by-id).
func onDisk(dev, disk string) bool {
	return partOf(dev, disk) || partOf(realDev(dev), realDev(disk))
}

func realDev(name string) string {
	if r, err := filepath.EvalSymlinks(name); err == nil {
		return r
	}
	return name
}

// partOf compares names: /dev/sda3 is a partition of /dev/sda, /dev/sdaa3 is
// one of another disk, as /dev/nvme0n10p3 is for /dev/nvme0n1.
func partOf(dev, disk string) bool {
	rest, ok := strings.CutPrefix(dev, disk)
	if !ok || disk == "" {
		return false
	}
	if rest == "" {
		return true
	}
	last := disk[len(disk)-1]
	mapper := strings.HasPrefix(disk, "/dev/mapper/")
	n, long := strings.CutPrefix(rest, "-part") // by-id, multipath
	switch {
	case long:
	case strings.HasPrefix(disk, "/dev/disk/"):
		return false // without "-part" it is another disk with a longer name
	case last >= '0' && last <= '9':
		if n, ok = strings.CutPrefix(rest, "p"); !ok {
			return false
		}
	case mapper:
		n = strings.TrimPrefix(rest, "p")
	}
	return n != "" && strings.Trim(n, "0123456789") == ""
}

func errSameVG(vg string) error {
	return fmt.Errorf("a volume group named %q already exists on this machine; restore on another machine, or boot an empty machine or VM from the Linux recovery ISO and restore there", vg)
}

// checkTarget makes sure the target is not in use and large enough, and
// attaches files and logical volumes as loop devices so partitions appear.
func (j *restoreJob) checkTarget() error {
	if err := j.checkTools(); err != nil {
		return err
	}
	t := j.opts.Target
	fi, err := os.Stat(t)
	if err != nil {
		return err
	}
	if mounted, err := inUse(t); err != nil {
		return err
	} else if mounted != "" {
		return fmt.Errorf("%s is in use (%s); choose an empty disk", t, mounted)
	}
	isDisk := false
	if fi.Mode()&os.ModeDevice != 0 {
		out, err := j.run("lsblk", "-dno", "TYPE", t)
		isDisk = err == nil && strings.TrimSpace(out) == "disk"
	}
	if isDisk {
		// The partitions are named after the disk, not after a link to it.
		if j.dev, err = filepath.EvalSymlinks(t); err != nil {
			return err
		}
	} else {
		if fi.Mode()&os.ModeDevice != 0 {
			// A logical volume, multipath or RAID: the loop device made of it
			// would hide who else uses it.
			j.dev = t
			if err := j.claimTarget(); err != nil {
				return err
			}
		}
		out, err := j.run("losetup", "--find", "--show", "--partscan", t)
		if err != nil {
			return err
		}
		j.loop = strings.TrimSpace(out)
		j.dev = j.loop
	}
	out, err := j.run("blockdev", "--getsize64", j.dev)
	if err != nil {
		return err
	}
	size, _ := strconv.ParseUint(strings.TrimSpace(out), 10, 64)
	if err := j.readSector(); err != nil {
		return err
	}
	if err := j.plan(size); err != nil {
		return err
	}
	return checkSectors(j.disk.Table, j.parts, j.sizes, j.sector) // the last step before the disk is erased
}

// readSector reads the logical sector size of the target.
func (j *restoreJob) readSector() error {
	out, err := j.run("blockdev", "--getss", j.dev)
	if err != nil {
		return err
	}
	if j.sector, err = strconv.ParseUint(strings.TrimSpace(out), 10, 64); err != nil || j.sector < 512 {
		return fmt.Errorf("sector size of %s: %q", j.dev, strings.TrimSpace(out))
	}
	return nil
}

// inUse reports a mount or holder that uses the device or its partitions.
func inUse(dev string) (string, error) {
	real, err := filepath.EvalSymlinks(dev)
	if err != nil {
		return "", err
	}
	// MOUNTPOINT on util-linux < 2.37 (#123): with an unknown column lsblk
	// fails, which would read as "not a block device" and hide a mount.
	mountCol := "MOUNTPOINTS"
	if help, err := command(context.Background(), "lsblk", "--help"); err == nil && !slices.Contains(lsblkColumns(help), "MOUNTPOINTS") {
		mountCol = "MOUNTPOINT"
	}
	out, err := command(context.Background(), "lsblk", "-J", "-o", "NAME,"+mountCol+",TYPE", real)
	if err != nil && mountCol == "MOUNTPOINTS" {
		// The column list could not be read: an older lsblk refuses
		// MOUNTPOINTS, ask for MOUNTPOINT.
		if o, e := command(context.Background(), "lsblk", "-J", "-o", "NAME,MOUNTPOINT,TYPE", real); e == nil {
			out, err = o, nil
		}
	}
	// A device whose mounts cannot be read is not taken for unused: the
	// restore would write over mounted file systems (0.72 review R1-3).
	isDev := false
	if fi, serr := os.Stat(real); serr == nil && fi.Mode()&os.ModeDevice != 0 {
		isDev = true
	}
	if err != nil {
		if isDev {
			return "", fmt.Errorf("cannot tell whether %s has mounted file systems: %w", real, err)
		}
		return "", nil // not a block device (file)
	}
	var tree struct {
		BlockDevices []lsblkDev `json:"blockdevices"`
	}
	if err := json.Unmarshal(out, &tree); err != nil && isDev {
		return "", fmt.Errorf("cannot tell whether %s has mounted file systems: %w", real, err)
	}
	var find func(d lsblkDev) string
	find = func(d lsblkDev) string {
		if m := d.mounts(); len(m) > 0 {
			return d.Name + " mounted at " + m[0]
		}
		for _, c := range d.Children {
			if s := find(c); s != "" {
				return s
			}
		}
		return ""
	}
	for _, d := range tree.BlockDevices {
		if s := find(d); s != "" {
			return s, nil
		}
	}
	return "", nil
}

// plan fits the partitions on a target of the given size: the last
// partition grows or shrinks with the disk (its file system is created new,
// so only the data has to fit).
func (j *restoreJob) plan(size uint64) error {
	nums := j.partNumbers()
	if len(nums) == 0 {
		return errors.New("the disk has no partitions")
	}
	last := j.parts[nums[len(nums)-1]]
	for _, n := range nums {
		if p := j.parts[n]; p.Start+p.Size > last.Start+last.Size {
			last = p
		}
	}
	const mib = 1 << 20
	tail := uint64(0)
	if j.disk.Table == "gpt" { // the second copy of the table: 16 KiB and its header
		tail = 16<<10 + max(j.sector, 512)
	}
	var room uint64 // whole MiB, 1 MiB kept free at the end
	if size > last.Start+mib {
		room = (size - last.Start - mib) &^ (mib - 1)
	}
	// A disk of the same size takes the partition as it was: rounded down, the
	// last extents of a volume group would not fit.
	if room < last.Size && last.Start+last.Size+tail <= size && last.Size%max(j.sector, 512) == 0 {
		room = last.Size
	}
	if minimum := j.minimumSize(last); room == 0 || room < minimum {
		return fmt.Errorf("target is too small: %s needed, %s available", human(last.Start+minimum+mib), human(size))
	}
	if room+64*mib < last.Size {
		j.note("partition %d shrunk from %s to %s to fit the target", last.Number, human(last.Size), human(room))
	} else if room > last.Size+64*mib {
		j.note("partition %d grown from %s to %s to use the target", last.Number, human(last.Size), human(room))
	}
	j.sizes[last.Number] = room
	return nil
}

// minimumSize is what the last partition needs at least: the data of its file
// system with some room, a physical volume up to its last extent, anything else
// its size but for 64 MiB.
func (j *restoreJob) minimumSize(p repo.SystemPartition) uint64 {
	if p.Size <= 64<<20 {
		return p.Size
	}
	less := p.Size - 64<<20
	switch p.Content {
	case "fs":
		for _, f := range j.lay.FileSystems {
			if f.Device == j.partName(p) {
				return min(less, max(f.Used+f.Used/5+256<<20, 512<<20))
			}
		}
	case "raw", "bios_grub": // written back as it was
		return p.Size
	case "lvm":
		for _, vg := range j.lay.VGs {
			pvs, _ := physicalVolumes(vg) // checkVGs refused what cannot be read
			for _, pv := range pvs {
				if pv.id == p.PVUUID && pv.need > 0 {
					return min(p.Size, pv.need)
				}
			}
		}
		return p.Size
	}
	return less
}

func (j *restoreJob) partNumbers() []int {
	var nums []int
	for n := range j.parts {
		nums = append(nums, n)
	}
	sort.Ints(nums)
	return nums
}

func (j *restoreJob) partName(p repo.SystemPartition) string {
	return partDevName(j.disk.Name, p.Number)
}

// partDev returns the target device of partition n.
func (j *restoreJob) partDev(n int) string {
	return path.Join(devDir, partDevName(filepath.Base(j.dev), n))
}

// gptArgs are the arguments of sgdisk that make the partitions where they were.
func (j *restoreJob) gptArgs() []string {
	// sgdisk moves the start of a partition to the next 2048 sectors unless it is
	// told otherwise. The first one of a Proxmox VE installation goes from sector
	// 34 to 2047 and could not be made at all (#218); others would not lie where
	// they were.
	args := []string{"--clear", "--set-alignment=1"}
	if j.disk.ID != "" {
		args = append(args, "--disk-guid="+j.disk.ID)
	}
	for _, n := range j.partNumbers() {
		p := j.parts[n]
		first := p.Start / j.sector
		lastS := (p.Start+j.sizes[n])/j.sector - 1
		args = append(args, fmt.Sprintf("--new=%d:%d:%d", n, first, lastS), fmt.Sprintf("--typecode=%d:%s", n, p.Type))
		if p.UUID != "" {
			args = append(args, fmt.Sprintf("--partition-guid=%d:%s", n, p.UUID))
		}
		if p.Name != "" {
			args = append(args, fmt.Sprintf("--change-name=%d:%s", n, p.Name))
		}
		if bits, err := strconv.ParseUint(strings.TrimPrefix(p.Flags, "0x"), 16, 64); err == nil {
			for b := 0; b < 64; b++ {
				if bits&(1<<b) != 0 {
					args = append(args, fmt.Sprintf("--attributes=%d:set:%d", n, b))
				}
			}
		}
	}
	return args
}

// clearStarts writes zeros over the first and last MiB of every place a
// partition will be. What an earlier system left there would be found as soon as
// the partition appears: udev starts the old volume group at once, and then the
// partition is in use (#218, a second restore onto the same disk).
func (j *restoreJob) clearStarts() error {
	const mib = 1 << 20
	f, err := os.OpenFile(j.dev, os.O_WRONLY, 0) // #nosec G304 -- the target disk, which is erased
	if err != nil {
		return err
	}
	zero := make([]byte, mib)
	for n, p := range j.parts {
		size := j.sizes[n]
		for _, at := range []uint64{p.Start, p.Start + size - min(size, mib)} {
			if _, err := f.WriteAt(zero[:min(size, mib)], int64(at)); err != nil { // #nosec G115 -- disk offsets are below 2^63
				_ = f.Close()
				return fmt.Errorf("clear the place of partition %d: %w", n, err)
			}
		}
	}
	return errors.Join(f.Sync(), f.Close())
}

// releaseTarget makes sure that nothing uses the target disk, before anything
// is erased. The volume groups of the system that was on it are active as soon
// as a machine (or the recovery medium) has started with the disk: they are
// deactivated, or LVM would refuse the new partitions once the old ones are gone.
func (j *restoreJob) releaseTarget() error {
	out, err := j.run("pvs", "--noheadings", "--separator", "|", "-o", "pv_name,vg_uuid,vg_name")
	if err != nil {
		out = "" // no LVM here
	}
	// By ID: this machine can have another group of the same name ("pve").
	type group struct {
		name  string
		pvs   []string // on the target
		other bool     // physical volumes on other disks too
	}
	groups := map[string]*group{}
	for _, l := range strings.Split(out, "\n") {
		f := strings.SplitN(strings.TrimSpace(l), "|", 3)
		if len(f) != 3 || f[1] == "" || !strings.HasPrefix(f[0], "/") {
			continue // in no group, or a missing volume ("[unknown]")
		}
		g := groups[f[1]]
		if g == nil {
			g = &group{name: f[2]}
			groups[f[1]] = g
		}
		if onDisk(f[0], j.dev) || onDisk(f[0], j.opts.Target) {
			g.pvs = append(g.pvs, f[0])
		} else {
			g.other = true
		}
	}
	for _, g := range groups {
		if len(g.pvs) == 0 {
			continue
		}
		if g.other {
			return fmt.Errorf("a volume group (%s) on %s also uses other disks of this machine; nothing was written; choose another disk", g.name, j.opts.Target)
		}
		// Only the volumes of the target are seen, so the name is clear.
		if _, err := j.run("vgchange", "--config", lvmOnly(g.pvs), "-an", g.name); err != nil {
			return fmt.Errorf("%s is in use (volume group %s): %w", j.opts.Target, g.name, err)
		}
	}
	return j.claimTarget()
}

// claimTarget refuses a disk that something still uses (LVM, RAID, encryption,
// a mount in another namespace): it cannot be opened exclusively. It is opened
// for reading only, as udev looks for volume groups again after a disk was
// open for writing.
func (j *restoreJob) claimTarget() error {
	for try := 0; ; try++ {
		f, err := os.OpenFile(j.dev, os.O_RDONLY|syscall.O_EXCL, 0) // #nosec G304 -- the target disk
		if err == nil {
			return f.Close()
		}
		if !errors.Is(err, syscall.EBUSY) {
			return err
		}
		if try == 10 {
			return fmt.Errorf("%s is in use by something on this machine (LVM, RAID, encryption or a mount); nothing was written; choose another disk, or stop what uses it", j.opts.Target)
		}
		time.Sleep(300 * time.Millisecond) // udev looks at the disk after every change
	}
}

func (j *restoreJob) partition() error {
	nums := j.partNumbers()
	_, _ = j.run("wipefs", "-a", j.dev)
	if j.disk.Table == "gpt" {
		if _, err := j.run("sgdisk", "--zap-all", j.dev); err != nil {
			return err
		}
	}
	if err := j.clearStarts(); err != nil {
		return err
	}
	if j.disk.Table == "gpt" {
		if _, err := j.run("sgdisk", append(j.gptArgs(), j.dev)...); err != nil {
			return err
		}
	} else {
		var b strings.Builder
		b.WriteString("label: dos\n")
		if j.disk.ID != "" {
			fmt.Fprintf(&b, "label-id: 0x%s\n", strings.TrimPrefix(j.disk.ID, "0x"))
		}
		b.WriteString("unit: sectors\n\n")
		for _, n := range nums {
			p := j.parts[n]
			fmt.Fprintf(&b, "%s : start=%d, size=%d, type=%s", j.partDev(n), p.Start/j.sector, j.sizes[n]/j.sector, strings.TrimPrefix(p.Type, "0x"))
			if p.Flags == "0x80" {
				b.WriteString(", bootable")
			}
			b.WriteString("\n")
		}
		f, err := os.CreateTemp("", "bz-sfdisk-*")
		if err != nil {
			return err
		}
		_, _ = f.WriteString(b.String())
		_ = f.Close()
		defer os.Remove(f.Name())
		in, err := os.Open(f.Name())
		if err != nil {
			return err
		}
		cmd := exec.CommandContext(j.ctx, "sfdisk", "--wipe", "always", j.dev) // #nosec G204 -- fixed program; arguments are separate values, no shell
		cmd.Stdin = in
		out, err := cmd.CombinedOutput()
		_ = in.Close()
		if err != nil {
			return fmt.Errorf("sfdisk: %w: %s", err, strings.TrimSpace(string(out)))
		}
	}
	_, _ = j.run("partprobe", j.dev)
	_, _ = j.run("udevadm", "settle")
	for _, n := range nums {
		if err := waitDev(j.ctx, j.partDev(n)); err != nil {
			return err
		}
	}
	j.res.Partitions = len(nums)
	return nil
}

func waitDev(ctx context.Context, p string) error {
	for i := 0; i < 50; i++ {
		if _, err := os.Stat(p); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	return fmt.Errorf("%s did not appear", p)
}

// bootCode writes the BIOS boot code: the MBR code area and, on MBR disks,
// the gap before the first partition (GRUB core image); on GPT disks the
// BIOS boot partition is written in partition order below.
func (j *restoreJob) bootCode() error {
	head, err := j.r.LoadBlob(j.ctx, repo.DataBlob, j.disk.Head)
	if err != nil {
		return fmt.Errorf("load disk head: %w", err)
	}
	f, err := os.OpenFile(j.dev, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	if len(head) >= 440 {
		if _, err := f.WriteAt(head[:440], 0); err != nil {
			return err
		}
	}
	if j.disk.Table == "dos" {
		first := uint64(len(head))
		for _, p := range j.parts {
			first = min(first, p.Start)
		}
		if first > 512 {
			if _, err := f.WriteAt(head[512:first], 512); err != nil {
				return err
			}
		}
	}
	if err := f.Sync(); err != nil {
		return err
	}
	for _, n := range j.partNumbers() {
		p := j.parts[n]
		if len(p.Raw) == 0 {
			continue
		}
		pf, err := os.OpenFile(j.partDev(n), os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		var off int64
		for _, id := range p.Raw {
			data, err := j.r.LoadBlob(j.ctx, repo.DataBlob, id)
			if err != nil {
				_ = pf.Close()
				return err
			}
			if _, err := pf.WriteAt(data, off); err != nil {
				_ = pf.Close()
				return err
			}
			off += int64(len(data))
		}
		_ = pf.Sync()
		_ = pf.Close()
	}
	return nil
}

// lvmRun runs an LVM command that sees only the physical volumes this restore
// makes.
func (j *restoreJob) lvmRun(name string, args ...string) (string, error) {
	var devs []string
	for _, n := range j.partNumbers() {
		if j.parts[n].Content == "lvm" {
			devs = append(devs, j.partDev(n))
		}
	}
	return j.run(name, append([]string{"--config", lvmOnly(devs)}, args...)...)
}

func (j *restoreJob) lvm() error {
	used := map[string]bool{}
	for _, n := range j.partNumbers() {
		if p := j.parts[n]; p.Content == "lvm" && p.VG != "" {
			used[p.VG] = true
		}
	}
	for _, vg := range j.lay.VGs {
		if !used[vg.Name] {
			continue
		}
		// Asked of the whole machine, unlike everything below.
		if out, err := j.run("vgs", "--noheadings", "-o", "vg_name", vg.Name); err == nil && strings.TrimSpace(out) != "" {
			return errSameVG(vg.Name)
		}
		cfg, err := os.CreateTemp("", "bz-vgcfg-*")
		if err != nil {
			return err
		}
		defer os.Remove(cfg.Name())
		_, err = cfg.WriteString(vg.Config)
		if err := errors.Join(err, cfg.Close()); err != nil {
			return err
		}
		for _, n := range j.partNumbers() {
			p := j.parts[n]
			if p.Content != "lvm" || p.VG != vg.Name {
				continue
			}
			if _, err := j.lvmRun("pvcreate", "-ff", "-y", "--uuid", p.PVUUID, "--restorefile", cfg.Name(), j.partDev(n)); err != nil {
				return err
			}
		}
		if _, err := j.lvmRun("vgcfgrestore", "--force", "-f", cfg.Name(), vg.Name); err != nil {
			return err
		}
		pools, err := j.dropThin(vg.Name)
		if err != nil {
			return err
		}
		if _, err := j.lvmRun("vgchange", "-ay", vg.Name); err != nil {
			return err
		}
		j.makeThin(vg.Name, pools)
		j.vgs = append(j.vgs, vg.Name)
	}
	_, _ = j.run("udevadm", "settle")
	return nil
}

// thinPool is a thin pool of the machine that was backed up.
type thinPool struct{ name, size, meta, chunk string }

// parseThin finds the thin pools and the number of volumes in them in the
// output of lvs (fields separated by |).
func parseThin(out string) (pools []thinPool, volumes int) {
	for _, l := range strings.Split(out, "\n") {
		f := strings.Split(strings.TrimSpace(l), "|")
		if len(f) != 5 {
			continue
		}
		switch f[1] {
		case "thin":
			volumes++
		case "thin-pool":
			pools = append(pools, thinPool{f[0], f[2], f[3], f[4]})
		}
	}
	return pools, volumes
}

// dropThin removes the thin pools of a volume group that was just recreated,
// with their volumes. A system backup does not hold what was in them (on a
// Proxmox VE host the disks of its VMs, #218), so the pool's own bookkeeping on
// the new disk is empty or rubbish, and the volume group could not be used.
func (j *restoreJob) dropThin(vg string) ([]thinPool, error) {
	out, err := j.lvmRun("lvs", "--noheadings", "--nosuffix", "--units", "b", "--separator", "|", "-o", "lv_name,segtype,lv_size,lv_metadata_size,chunk_size", vg)
	if err != nil {
		return nil, err
	}
	pools, volumes := parseThin(out)
	for _, p := range pools {
		if _, err := j.lvmRun("lvremove", "-ff", "-y", vg+"/"+p.name); err != nil {
			return nil, err
		}
	}
	if volumes > 0 {
		j.note("what was in the thin pools of the volume group %s (volumes: %d) is not in a system backup; on a Proxmox VE host these are the disks of VMs and containers, which come back from their own backups", vg, volumes)
	}
	return pools, nil
}

// makeThin creates the thin pools again, empty. The machine starts without
// them too.
func (j *restoreJob) makeThin(vg string, pools []thinPool) {
	for _, p := range pools {
		args := []string{"-y", "--type", "thin-pool", "-L", p.size + "b", "-n", p.name}
		if p.meta != "" && p.meta != "0" {
			args = append(args, "--poolmetadatasize", p.meta+"b")
		}
		if p.chunk != "" && p.chunk != "0" {
			args = append(args, "--chunksize", p.chunk+"b")
		}
		if _, err := j.lvmRun("lvcreate", append(args, vg)...); err != nil {
			j.note("the empty thin pool %s/%s could not be created again, create it by hand: %v", vg, p.name, err)
		}
	}
}

// devDir holds the device nodes (tests replace it).
var devDir = "/dev"

// fsDev maps a file system device of the layout to the target device: a
// partition of the disk that is restored, or a logical volume of a volume group
// this restore made. Anything else was on another disk (false).
func (j *restoreJob) fsDev(device string) (string, bool) {
	for _, n := range j.partNumbers() {
		if j.partName(j.parts[n]) == device {
			return j.partDev(n), true
		}
	}
	if vg, lv, ok := splitLV(device); ok && slices.Contains(j.vgs, vg) {
		return path.Join(devDir, vg, lv), true
	}
	return "", false
}

// checkLV makes sure that dev, found by its name below /dev, is the volume of
// that volume group: a group can have the name of a folder there
// ("mapper"), and the device of another disk would be meant.
func (j *restoreJob) checkLV(device, dev string) error {
	vg, lv, ok := splitLV(device)
	if !ok || !slices.Contains(j.vgs, vg) {
		return nil // a partition
	}
	double := func(s string) string { return strings.ReplaceAll(s, "-", "--") }
	own := path.Join(devDir, "mapper", double(vg)+"-"+double(lv))
	if err := waitDev(j.ctx, own); err != nil {
		return err
	}
	a, err := filepath.EvalSymlinks(dev)
	if err != nil {
		return err
	}
	b, err := filepath.EvalSymlinks(own)
	if err != nil {
		return err
	}
	if a != b {
		return fmt.Errorf("%s is not the logical volume %s of the restored disk; nothing was written to it", dev, device)
	}
	return nil
}

func (j *restoreJob) mkfs() error {
	for _, fs := range append(append([]repo.SystemFS{}, j.lay.FileSystems...), j.lay.Swap...) {
		dev, ok := j.fsDev(fs.Device)
		if !ok {
			if fs.Type != "swap" && strings.Contains(fs.Device, "/") {
				j.note("%s was on a volume of another disk (%s): its files were put into the file system above it", fs.MountPoint, fs.Device)
			}
			continue // on another disk
		}
		if err := waitDev(j.ctx, dev); err != nil {
			return err
		}
		if err := j.checkLV(fs.Device, dev); err != nil {
			return err
		}
		var args []string
		var tool string
		switch fs.Type {
		case "ext2", "ext3", "ext4":
			tool = "mkfs." + fs.Type
			args = append([]string{"-F", "-q", "-U", fs.UUID}, fs.MkfsArgs...)
			if fs.Label != "" {
				args = append(args, "-L", fs.Label)
			}
		case "xfs":
			tool = "mkfs.xfs"
			m := "uuid=" + fs.UUID
			for i := 0; i+1 < len(fs.MkfsArgs); i += 2 {
				if fs.MkfsArgs[i] == "-m" {
					m += "," + fs.MkfsArgs[i+1]
				}
			}
			args = []string{"-f", "-q", "-m", m}
			if fs.Label != "" {
				args = append(args, "-L", fs.Label)
			}
		case "vfat":
			tool = "mkfs.vfat"
			args = append(append([]string{}, fs.MkfsArgs...), "-i", strings.ReplaceAll(fs.UUID, "-", ""))
			if fs.Label != "" {
				args = append(args, "-n", fs.Label)
			}
		case "swap":
			tool = "mkswap"
			args = []string{"-U", fs.UUID}
			if fs.Label != "" {
				args = append(args, "-L", fs.Label)
			}
		default:
			return fmt.Errorf("cannot create a %s file system", fs.Type)
		}
		args = append(args, dev)
		if out, err := j.run(tool, args...); err != nil {
			return fmt.Errorf("%s: %w %s", dev, err, out)
		}
		if fs.Type != "swap" {
			j.res.FileSystems = append(j.res.FileSystems, fmt.Sprintf("%s %s on %s", fs.MountPoint, fs.Type, dev))
		}
	}
	return nil
}

// mount mounts the new file systems on a folder inside a private one (0700,
// root's): a mount hides the mode of the folder it is on, so mounted straight
// on the private folder every local user could reach the restored files while
// the restore runs. Setuid programs and device files of the backup get their
// modes as always but do not work here.
func (j *restoreJob) mount() error {
	dir, err := os.MkdirTemp("", "backupzit-restore-")
	if err != nil {
		return err
	}
	j.tmp, j.mnt = dir, filepath.Join(dir, "root")
	if err := os.Mkdir(j.mnt, 0o700); err != nil {
		return err
	}
	for _, fs := range j.lay.FileSystems { // sorted by mount point length
		dev, ok := j.fsDev(fs.Device)
		if !ok {
			continue
		}
		mp := filepath.Join(j.mnt, fs.MountPoint)
		if err := os.MkdirAll(mp, 0o755); err != nil { // #nosec G301 -- folder of restored or copied files, like the original
			return err
		}
		if _, err := j.run("mount", "-t", fs.Type, "-o", "nosuid,nodev", dev, mp); err != nil {
			return err
		}
		j.mounts = append(j.mounts, mp)
	}
	return nil
}

func (j *restoreJob) files() error {
	st, err := restorer.Run(j.ctx, j.r, j.sn, restorer.Options{Target: j.mnt, Progress: j.opts.Progress, CheckSpace: true})
	if st != nil {
		j.res.Files, j.res.Bytes = st.Files, st.Bytes
		if len(st.Errors) > 20 {
			j.res.Errors = append(st.Errors[:20], fmt.Sprintf("... and %d more", len(st.Errors)-20))
		} else {
			j.res.Errors = st.Errors
		}
	}
	return err
}

// bootloader makes the restored system bootable. BIOS: the boot code was
// written as blocks. UEFI: the firmware of a new machine has no boot entry,
// so the boot loader is also installed at the removable-media path
// \EFI\BOOT\BOOTX64.EFI, which every UEFI firmware starts.
func (j *restoreJob) bootloader() error {
	if j.opts.NewHardware {
		j.adaptNetwork()
	}
	if j.opts.DisableAgent {
		const cfg = "etc/backupzit/agent.json"
		if j.inRoot(func(r *os.Root) error { return r.Rename(cfg, cfg+".original") }) == nil {
			j.res.Notes = append(j.res.Notes, "the BackupZit agent in the restored system was unenrolled (it would report as the original machine); enroll it as a new machine if needed")
		}
	}
	j.selinuxRelabel()
	if j.opts.RebuildInitramfs || j.opts.NewHardware {
		j.rebuildInitramfs()
	}
	if !j.lay.UEFI {
		j.res.Boot = "BIOS: boot code restored"
		return nil
	}
	var esp string
	for _, fs := range j.lay.FileSystems {
		if fs.Type == "vfat" && (fs.MountPoint == "/boot/efi" || fs.MountPoint == "/efi" || fs.MountPoint == "/boot") {
			esp = strings.TrimPrefix(fs.MountPoint, "/")
		}
	}
	if esp == "" {
		j.res.Boot = "UEFI: no EFI system partition found"
		j.res.Notes = append(j.res.Notes, "no EFI system partition in the backup; the system may not boot")
		return nil
	}
	return j.inRoot(func(r *os.Root) error { return j.defaultLoader(r, esp) })
}

// defaultLoader installs the boot loader in the EFI system partition esp (a
// folder of the restored system) at the path every UEFI firmware starts. A
// partition that was on another disk is not mounted there: then esp is an
// ordinary folder of the backup, which could be a link.
func (j *restoreJob) defaultLoader(r *os.Root, esp string) error {
	efi := findFold(r, esp, "EFI", true)
	if efi == "" {
		j.res.Boot = "UEFI: EFI directory missing"
		return nil
	}
	boot := findFold(r, efi, "BOOT", true)
	if boot != "" && findFold(r, boot, "BOOTX64.EFI", false) != "" {
		j.res.Boot = "UEFI: boot loader at the default path"
		return nil
	}
	for _, e := range readDir(r, efi) {
		if !e.IsDir() || strings.EqualFold(e.Name(), "BOOT") {
			continue
		}
		dir := filepath.Join(efi, e.Name())
		loader := findFold(r, dir, "shimx64.efi", false)
		if loader == "" {
			loader = findFold(r, dir, "grubx64.efi", false)
		}
		if loader == "" {
			continue
		}
		if boot == "" {
			boot = filepath.Join(efi, "BOOT")
			_ = r.Mkdir(boot, 0o755)
		}
		for _, f := range readDir(r, dir) {
			if f.Type().IsRegular() {
				_ = copyFile(r, filepath.Join(dir, f.Name()), filepath.Join(boot, f.Name()))
			}
		}
		if err := copyFile(r, loader, filepath.Join(boot, "BOOTX64.EFI")); err != nil {
			return err
		}
		j.res.Boot = fmt.Sprintf("UEFI: %s installed as the default boot loader", filepath.Join("EFI", e.Name(), filepath.Base(loader)))
		return nil
	}
	j.res.Boot = "UEFI: no GRUB or shim found in the EFI partition"
	j.res.Notes = append(j.res.Notes, "the EFI partition has no known boot loader; add a boot entry in the firmware")
	return nil
}

// initramfsScript runs dracut of the restored system. Its programs are those
// of the backup, and a taken-over machine's dracut must not become root on
// the Proxmox host or the machine that restores (0.80): it gets namespaces of
// its own, a /dev with only the harmless devices, a read-only /sys, a /proc
// whose switches for the whole machine are read-only (/proc/sysrq-trigger
// restarts it, whatever the namespace), an empty /run, and few capabilities (no
// mounts, devices, modules or tracing). It has no terminal: setsid (in
// rebuildInitramfs) takes it out of the session of the shell that started the
// restore, and there is no /dev/tty: a program could type into that shell. The
// restored root is moved over / first, so that leaving the chroot leads
// nowhere else. The mounts end with the command; the host's own, such as
// /sys/fs/cgroup, are never touched (unmounting them kept every VM of a node
// from starting: "unknown cgroup mode").
const initramfsScript = `set -e
cd "$1"
for d in dev proc sys run; do [ -L "$d" ] && exit 1; mkdir -p "$d"; done
mount -t tmpfs -o mode=755,nosuid tmpfs dev
for n in null zero full random urandom; do : > "dev/$n"; mount --bind "/dev/$n" "dev/$n"; done
ln -s /proc/self/fd dev/fd; ln -s fd/0 dev/stdin; ln -s fd/1 dev/stdout; ln -s fd/2 dev/stderr; mkdir dev/shm
mount -t proc -o nosuid,nodev,noexec proc proc
for p in sys sysrq-trigger irq bus fs acpi scsi; do
  [ -e "proc/$p" ] || continue
  mount --bind "proc/$p" "proc/$p"; mount -o remount,bind,ro,nosuid,nodev,noexec "proc/$p"
done
for p in kcore keys key-users timer_list latency_stats sched_debug kmsg kallsyms; do
  [ ! -f "proc/$p" ] || mount --bind /dev/null "proc/$p"
done
mount -t sysfs -o ro,nosuid,nodev,noexec sysfs sys
mount -t tmpfs -o mode=755,nosuid,nodev tmpfs run
mount --move . /
exec env -i PATH=/usr/sbin:/usr/bin:/sbin:/bin HOME=/root LC_ALL=C DRACUT_NO_MKNOD=1 setpriv --no-new-privs --inh-caps=-all \
  --bounding-set=-all,+chown,+dac_override,+fowner,+fsetid,+setuid,+setgid,+setfcap,+sys_chroot \
  chroot . dracut -f --regenerate-all --no-hostonly`

// rebuildInitramfs runs dracut in the restored system so it contains all
// storage drivers (RHEL-like systems build host-only images).
func (j *restoreJob) rebuildInitramfs() {
	if _, err := os.Stat(filepath.Join(j.mnt, "usr/bin/dracut")); err != nil {
		return // Debian/Ubuntu include the common drivers by default
	}
	if out, err := j.run("setsid", "--wait", "unshare", "--mount", "--propagation", "private", "--pid", "--fork", "--net", "--ipc", "--uts", "sh", "-c", initramfsScript, "sh", j.mnt); err != nil {
		j.res.Notes = append(j.res.Notes, "initramfs not rebuilt: "+strings.TrimSpace(out)+" "+err.Error())
	} else {
		j.res.Notes = append(j.res.Notes, "initramfs rebuilt with all drivers (dracut)")
	}
}

func (j *restoreJob) cleanup() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	j.ctx = ctx
	if len(j.mounts) > 0 {
		_, _ = j.run("sync")
	}
	for i := len(j.mounts) - 1; i >= 0; i-- {
		if _, err := j.run("umount", j.mounts[i]); err != nil {
			_, _ = j.run("umount", "-l", j.mounts[i])
		}
	}
	if j.tmp != "" { // empty once everything is unmounted
		_ = os.Remove(j.mnt)
		_ = os.Remove(j.tmp)
	}
	for _, vg := range j.vgs {
		_, _ = j.lvmRun("vgchange", "-an", vg)
	}
	if j.loop != "" {
		_, _ = j.run("losetup", "-d", j.loop)
	}
}

func human(b uint64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := uint64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}

// inRoot changes files of the restored system. Links in it are followed only
// inside it: a backup can hold /.autorelabel as a link to a file of the
// machine that restores.
func (j *restoreJob) inRoot(fn func(r *os.Root) error) error {
	r, err := os.OpenRoot(j.mnt)
	if err != nil {
		return err
	}
	defer r.Close()
	return fn(r)
}

// adaptNetwork rewrites network settings that only apply to the old
// network cards: netplan "match: macaddress" (common in cloud images) and
// udev persistent-net rules.
func (j *restoreJob) adaptNetwork() {
	_ = j.inRoot(func(r *os.Root) error { j.adaptNetworkIn(r); return nil })
}

func (j *restoreJob) adaptNetworkIn(r *os.Root) {
	for _, e := range readDir(r, "etc/netplan") {
		if !strings.HasSuffix(e.Name(), ".yaml") {
			continue
		}
		f := filepath.Join("etc/netplan", e.Name())
		b, perm, err := readConfig(r, f)
		if err != nil {
			continue
		}
		var out []string
		changed := false
		for _, line := range strings.Split(string(b), "\n") {
			t := strings.TrimSpace(line)
			switch {
			case strings.HasPrefix(t, "macaddress:"):
				indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
				out = append(out, indent+`name: "e*"`)
				changed = true
				continue
			case strings.HasPrefix(t, "set-name:"):
				changed = true
				continue
			}
			out = append(out, line)
		}
		if changed {
			if err := r.WriteFile(f, []byte(strings.Join(out, "\n")), perm); err != nil {
				continue
			}
			j.res.Notes = append(j.res.Notes, fmt.Sprintf("/%s: network settings now apply to any wired interface instead of the old MAC address", f))
		}
	}
	const rules = "etc/udev/rules.d/70-persistent-net.rules"
	if r.Rename(rules, rules+".backupzit-old") == nil {
		j.res.Notes = append(j.res.Notes, "/etc/udev/rules.d/70-persistent-net.rules disabled (bound to the old network cards)")
	}
	if b, _, err := readConfig(r, "etc/network/interfaces"); err == nil && strings.Contains(string(b), "hwaddress") {
		j.res.Notes = append(j.res.Notes, "/etc/network/interfaces refers to MAC addresses; check the network settings of the restored system")
	}
}

// checkTools makes sure the programs needed for this layout exist (a Linux
// live system may lack some) and names the packages to install.
func (j *restoreJob) checkTools() error {
	need := map[string]string{"wipefs": "util-linux", "blockdev": "util-linux", "losetup": "util-linux", "mount": "util-linux", "lsblk": "util-linux", "unshare": "util-linux", "setsid": "util-linux"}
	if j.disk.Table == "gpt" {
		need["sgdisk"] = "gdisk"
	} else {
		need["sfdisk"] = "fdisk"
	}
	for _, fs := range append(append([]repo.SystemFS{}, j.lay.FileSystems...), j.lay.Swap...) {
		switch fs.Type {
		case "ext2", "ext3", "ext4":
			need["mkfs."+fs.Type] = "e2fsprogs"
		case "xfs":
			need["mkfs.xfs"] = "xfsprogs"
		case "vfat":
			need["mkfs.vfat"] = "dosfstools"
		case "swap":
			need["mkswap"] = "util-linux"
		}
	}
	if len(j.lay.VGs) > 0 {
		need["pvcreate"], need["vgcfgrestore"], need["vgchange"] = "lvm2", "lvm2", "lvm2"
	}
	var missing []string
	pkgs := map[string]bool{}
	for tool, pkg := range need {
		if _, err := exec.LookPath(tool); err != nil {
			missing = append(missing, tool)
			pkgs[pkg] = true
		}
	}
	if len(missing) == 0 {
		return nil
	}
	sort.Strings(missing)
	var p []string
	for k := range pkgs {
		p = append(p, k)
	}
	sort.Strings(p)
	return fmt.Errorf("missing programs %s; install the packages %s (e.g. apt install %s)", strings.Join(missing, ", "), strings.Join(p, ", "), strings.Join(p, " "))
}

// selinuxRelabel makes a restored SELinux system (RHEL, Rocky, Alma, Fedora)
// relabel its files on the first boot. The files keep their labels from the
// backup, but the root folder of each file system is not a file of the
// backup and stays unlabeled; with SELinux enforcing, that alone blocks
// every program ("libc.so.6: Permission denied"). /.autorelabel makes the
// system relabel everything once and restart, as after a restore with
// Relax-and-Recover.
func (j *restoreJob) selinuxRelabel() {
	var config []byte
	if err := j.inRoot(func(r *os.Root) (err error) {
		config, _, err = readConfig(r, "etc/selinux/config")
		return err
	}); err != nil || !selinuxActive(config) {
		return
	}
	if err := j.inRoot(func(r *os.Root) error {
		f, err := createNew(r, ".autorelabel", 0o644)
		if err != nil {
			return err
		}
		return f.Close()
	}); err != nil {
		j.res.Notes = append(j.res.Notes, "SELinux: could not request a relabel on the first boot ("+err.Error()+"); run fixfiles -F onboot in the restored system")
		return
	}
	j.res.Notes = append(j.res.Notes, "SELinux: the restored system relabels its files on the first boot and restarts once")
}
