package pve

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/diskimg"
	"github.com/max-zit/backupzit/internal/leftover"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/vmlock"
)

// BackupOptions select the guests to back up.
type BackupOptions struct {
	// VMIDs lists the guests; nil means all guests on this node.
	VMIDs []int
	// Exclude lists guests skipped when VMIDs is nil.
	Exclude  []int
	Hostname string
	Version  string
	Tags     []string
	// Progress is called with bytes read and total bytes to read.
	Progress func(done, total uint64)
	// Log receives progress messages.
	Log func(msg string, args ...any)
	// VMStarted and VMFinished (optional) tell which VM the backup works
	// on and the result of each, for the run's progress (0.57).
	VMStarted  func(name string, total int)
	VMFinished func(name string, failed bool)
	// TempStorage (optional) is the storage for the temporary images of
	// running VMs without storage snapshots (access.go).
	TempStorage string
}

// Backup snapshots the selected guests and stores their disks and
// configurations in one repository snapshot. Guests that fail are listed in
// the snapshot's errors; Backup fails only if no guest could be saved.
func Backup(ctx context.Context, r *repo.Repository, opts BackupOptions) (*repo.Snapshot, error) {
	if opts.Log == nil {
		opts.Log = func(string, ...any) {}
	}
	inv, err := GetInventory(ctx)
	if err != nil {
		return nil, fmt.Errorf("list guests: %w", err)
	}
	if opts.Hostname == "" {
		opts.Hostname = inv.Node
	}
	stores, err := readStorage()
	if err != nil {
		return nil, fmt.Errorf("read storage configuration: %w", err)
	}

	byID := map[int]Guest{}
	for _, g := range inv.Guests {
		byID[g.VMID] = g
	}
	var guests []Guest
	var stats repo.SnapshotStats
	addErr := func(item string, err error) { stats.Errors = append(stats.Errors, fmt.Sprintf("%s: %v", item, err)) }
	if opts.VMIDs == nil {
		excl := map[int]bool{}
		for _, id := range opts.Exclude {
			excl[id] = true
		}
		for _, g := range inv.Guests {
			if g.Node != inv.Node || excl[g.VMID] {
				continue
			}
			if conf, _, _ := guestConf(g); reserved(conf) {
				opts.Log("guest left out: a restore is creating it now", "vmid", g.VMID)
				continue
			}
			guests = append(guests, g)
		}
	} else {
		for _, id := range opts.VMIDs {
			g, ok := byID[id]
			switch {
			case !ok:
				stats.Missing = append(stats.Missing, repo.MissingGuest(id))
				addErr(fmt.Sprintf("guest %d", id), errors.New("does not exist (any more)"))
			case g.Node != inv.Node:
				stats.Missing = append(stats.Missing, repo.MissingGuest(id))
				addErr(guestLabel(g), fmt.Errorf("runs on node %s; this agent is on %s — install the BackupZit agent on %s", g.Node, inv.Node, g.Node))
			default:
				guests = append(guests, g)
			}
		}
	}
	if len(guests) == 0 && len(stats.Errors) == 0 {
		return nil, errors.New("no virtual machines or containers to back up on this node")
	}

	// Disk sizes for progress.
	var total, done uint64
	for _, g := range guests {
		total += configuredSize(g)
	}
	progress := func(n uint64) {
		done += n
		if opts.Progress != nil {
			opts.Progress(done, max(total, done))
		}
	}
	// Changed block tracking: the bitmaps of the previous backups are
	// dropped only once this backup is saved.
	// The readable snapshots suffice: one unreadable file must not turn
	// every disk into a full read and leave the old bitmaps in QEMU.
	snaps, skipped, err := r.ListReadableSnapshots(ctx)
	if err != nil {
		opts.Log("earlier backups could not be listed; every disk is read in full", "err", err)
	}
	for _, s := range skipped {
		opts.Log("unreadable snapshot file skipped", "file", s)
	}
	prev := previousDisks(snaps)
	prevVolumes := previousVolumes(ctx, r, snaps, opts.Hostname)
	volumes := map[string]repo.Node{}
	var trackers []*tracker
	saved := false
	defer func() {
		for _, t := range trackers {
			t.finish(saved)
		}
	}()
	var bytesRead uint64

	start := time.Now()
	before := r.Stats()
	sn := &repo.Snapshot{
		Time:           start.UTC(),
		Hostname:       opts.Hostname,
		Tags:           append([]string{"proxmox"}, opts.Tags...),
		ProgramVersion: opts.Version,
	}
	for i, g := range guests {
		if r.UploadErr() != nil {
			// A pack upload failed (a full storage): nothing more can be
			// saved, and the next guest would only fail with that error
			// after its snapshot and reads (#86). The error stays with the
			// guest that met it.
			if ctx.Err() != nil {
				return nil, leftover.CancelError(ctx.Err(), stats.Errors)
			}
			for _, rest := range guests[i:] {
				addErr(guestLabel(rest), repo.ErrNotStarted)
				stats.Failed = append(stats.Failed, guestLabel(rest))
			}
			break
		}
		opts.Log("backing up guest", "vmid", g.VMID, "name", g.Name)
		if opts.VMStarted != nil {
			opts.VMStarted(guestLabel(g), len(guests))
		}
		stored := r.Stats().StoredBytes
		gi, trk, warns, err := backupGuest(ctx, r, stores, g, sn, guestRun{prev: prev, prevVolumes: prevVolumes, volumes: volumes, progress: progress, read: &bytesRead, log: opts.Log, temp: opts.TempStorage})
		for _, w := range warns {
			addErr(guestLabel(g), errors.New(w))
		}
		if trk != nil {
			if err != nil {
				trk.finish(false)
			} else {
				trackers = append(trackers, trk)
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, leftover.CancelError(ctx.Err(), stats.Errors) // with what its clean-up reported
			}
			addErr(guestLabel(g), err)
			stats.Failed = append(stats.Failed, guestLabel(g))
			if opts.VMFinished != nil {
				opts.VMFinished(guestLabel(g), true)
			}
			continue
		}
		gi.New = new(r.Stats().StoredBytes - stored)
		sn.Guests = append(sn.Guests, *gi)
		sn.Paths = append(sn.Paths, fmt.Sprintf("%s/%d", g.Type, g.VMID))
		stats.Files++
		if opts.VMFinished != nil {
			opts.VMFinished(guestLabel(g), false)
		}
	}
	if len(sn.Guests) == 0 {
		return nil, fmt.Errorf("no guest could be backed up: %s", strings.Join(stats.Errors, "; "))
	}
	for _, img := range sn.Images {
		stats.Bytes += img.Partitions[0].StoredBytes
	}
	for _, g := range sn.Guests {
		for _, d := range g.Disks {
			stats.Bytes += d.Bytes
		}
	}
	stats.BytesRead = bytesRead

	// Container volumes stored as files; empty for VMs only.
	treeID, err := saveVolumeTree(ctx, r, sn.Guests, volumes)
	if err != nil {
		return nil, err
	}
	if err := r.Flush(ctx); err != nil {
		return nil, err
	}
	after := r.Stats()
	stats.BytesAdded = after.RawBytes - before.RawBytes
	stats.BytesStored = after.StoredBytes - before.StoredBytes
	stats.Duration = time.Since(start)
	sn.Tree = treeID
	sn.Stats = stats
	if _, err := r.SaveSnapshot(ctx, sn); err != nil {
		return nil, fmt.Errorf("save snapshot: %w", err)
	}
	saved = true
	return sn, nil
}

// guestRun is what backupGuest needs from the whole backup.
type guestRun struct {
	prev map[string]diskimg.Previous
	// prevVolumes are the volumes stored as files in earlier backups, by
	// path in the tree; volumes receives those of this backup.
	prevVolumes map[string]*repo.Node
	volumes     map[string]repo.Node
	progress    func(uint64) // bytes done (read or taken from the previous backup)
	read        *uint64      // bytes actually read
	log         func(string, ...any)
	temp        string // BackupOptions.TempStorage
}

// guestLabel names a guest in messages and in Stats.Failed. Retention
// matches Stats.Failed against this format (repo.FailKey): keep in step.
func guestLabel(g Guest) string {
	kind := "VM"
	if g.Type == "lxc" {
		kind = "CT"
	}
	if g.Name != "" {
		return fmt.Sprintf("%s %d (%s)", kind, g.VMID, g.Name)
	}
	return fmt.Sprintf("%s %d", kind, g.VMID)
}

// snapshotCapable reports whether a volume can be read from a guest
// snapshot.
func snapshotCapable(st storage, volname string) bool {
	switch st.Type {
	case "lvmthin", "rbd":
		return true
	case "zfspool":
		return true // zvols, and subvolumes read as files
	case "dir", "nfs", "cifs", "glusterfs", "cephfs":
		return volumeFormat(volname) == "qcow2"
	}
	return false
}

// vmLockKey names a guest for vmlock: backups, in-place restores and
// replica updates of one guest on this node run one at a time.
func vmLockKey(vmid int) string { return fmt.Sprintf("pve-%d", vmid) }

func backupGuest(ctx context.Context, r *repo.Repository, stores map[string]storage, g Guest, sn *repo.Snapshot, run guestRun) (*repo.Guest, *tracker, []string, error) {
	// One BackupZit operation per guest at a time: the sweep of old
	// snapshots removes every backupzit_* snapshot, also the live one of a
	// parallel run (M-13). The lock comes first, so the guest's state
	// (running, configuration, disks) is read after a long wait and not
	// before, and it is held until QEMU's NBD server is stopped: there is
	// one per VM, and stopping it later would end the export of the run
	// that waited.
	unlockVM, free := vmlock.TryLock(vmLockKey(g.VMID))
	if !free {
		// For example the end of an instant recovery, which moves its disks.
		if run.log != nil {
			run.log("waiting for another operation of BackupZit on this guest", "vmid", g.VMID)
		}
		var err error
		if unlockVM, err = vmlock.Lock(ctx, vmLockKey(g.VMID)); err != nil {
			return nil, nil, nil, err
		}
	}
	defer unlockVM()
	gi, trk, warns, err := backupGuestDisks(ctx, r, stores, g, sn, run)
	if trk != nil && trk.started {
		trk.stopServer()
	}
	return gi, trk, warns, err
}

func backupGuestDisks(ctx context.Context, r *repo.Repository, stores map[string]storage, g Guest, sn *repo.Snapshot, run guestRun) (gi *repo.Guest, trk *tracker, warns []string, err error) {
	cfgPath, err := configPath(g.Type, g.VMID)
	if err != nil {
		return nil, nil, nil, err
	}
	raw, err := os.ReadFile(cfgPath) // #nosec G304 -- Proxmox VE configuration files and the agent's work files
	if err != nil {
		return nil, nil, nil, err
	}
	conf := string(raw)
	if reserved(conf) {
		return nil, nil, nil, errors.New("a restore to this ID was not finished; there is nothing to back up yet")
	}
	disks, warns := configDisks(g.Type, conf)

	running := guestRunning(ctx, g)
	useSnap := !g.Template
	for _, d := range disks {
		sid, vol, _ := strings.Cut(d.Volume, ":")
		st, ok := stores[sid]
		if !ok {
			return nil, nil, warns, fmt.Errorf("%s: unknown storage %q", d.Key, sid)
		}
		if volumeFormat(vol) == "subvol" && !isFilesVolume(st, vol) {
			return nil, nil, warns, fmt.Errorf("%s: container volumes that are directories on %s storage are not supported yet (only on ZFS)", d.Key, st.Type)
		}
		if !snapshotCapable(st, vol) {
			if d.CloudInit {
				continue
			}
			useSnap = false
		}
	}
	// A running VM with a disk that cannot be read from a storage snapshot:
	// QEMU keeps the state of one moment for the backup (access.go).
	useView := !useSnap && running && g.Type == "qemu"
	if !useSnap && running && !useView {
		return nil, nil, warns, errors.New("the container is running and one of its volumes is on storage without snapshot support (" +
			"supported: LVM-thin, ZFS, Ceph RBD); stop it during the backup or move the volume")
	}

	gi = &repo.Guest{
		Platform: "proxmox", Type: g.Type, VMID: g.VMID, Name: g.Name, Node: g.Node, Running: running,
		Config: cleanConfig(conf),
	}
	// backupGuest holds the guest's vmlock: the sweep below cannot remove
	// the live snapshot of a parallel run.
	snap := ""
	var view *access
	switch {
	case useView:
		if err := lockRunning(ctx, g); err != nil {
			return nil, nil, warns, err
		}
		defer unlockGuest(g)
		// Read again under the lock: nobody can change the disks now.
		if now, ok, err := guestConf(g); err != nil || !ok || !sameConfig(now, conf) {
			return nil, nil, warns, errors.Join(errors.New("the VM's configuration changed while its backup began; run the backup again"), err)
		}
		var keys []string
		for _, d := range disks {
			if !d.CloudInit && d.Key != "tpmstate0" {
				keys = append(keys, d.Key)
			}
		}
		temp, tempErr := chooseTemp(ctx, stores, run.temp)
		if tempErr != nil {
			return nil, nil, warns, tempErr
		}
		outer := ctx
		vctx, giveUp := context.WithCancelCause(ctx)
		defer giveUp(nil)
		// The clean-up below runs with the VM still locked and its image
		// guard stopped.
		defer func() {
			if cause := context.Cause(vctx); err != nil && outer.Err() == nil && cause != nil {
				err = cause
			} else if err != nil && outer.Err() == nil && !guestRunning(outer, g) {
				err = fmt.Errorf("the VM was shut down during its backup: %w", err)
			}
		}()
		var terr error
		if trk, terr = startTracking(ctx, g.VMID, keys, run.log); terr != nil {
			run.log("no changed block tracking for this VM; its disks are read completely", "vmid", g.VMID, "err", terr)
			trk = nil
		}
		stop := temp.guard(vctx, giveUp)
		freeze := freezeWanted(conf) && agentRunning(ctx, g.VMID)
		v, vwarns, verr := openAccess(vctx, g, keys, temp, freeze, run.log)
		warns = append(warns, vwarns...)
		if verr != nil {
			stop()
			return nil, trk, warns, verr
		}
		view = v
		defer func() {
			stop()
			warns = append(warns, view.close()...)
			if trk != nil {
				trk.started = false // the server was the view's
			}
		}()
		if trk != nil {
			trk.sock, trk.started = view.sock, true
		}
		trk.verify(ctx)
		run.log("the running VM is read through QEMU, without a storage snapshot", "vmid", g.VMID, "temporary data", temp.String())
		ctx = vctx
		switch {
		case view.frozen:
			gi.Consistency = "state of one moment kept by QEMU, file systems frozen by the QEMU guest agent"
		case view.freezeErr != "":
			gi.Consistency = "crash-consistent state of one moment kept by QEMU"
			warns = append(warns, "the QEMU guest agent could not freeze the file systems, so the backup is only crash-consistent: "+view.freezeErr)
		default:
			gi.Consistency = "crash-consistent state of one moment kept by QEMU (file systems not frozen: no QEMU guest agent running in the VM, or switched off for backups)"
		}
	case useSnap:
		// Remove snapshots left behind by an interrupted backup.
		for _, n := range snapshotNames(conf) {
			if strings.HasPrefix(n, snapPrefix) {
				it := snapshotItem(g, n)
				if at, ok := snapshotTime(n); ok {
					it.Created = at
				}
				leftover.Add(context.Background(), it) // since when, for the console
				if _, err := removeGuestSnapshot(ctx, g, n, nil); err != nil {
					warns = append(warns, fmt.Sprintf("the snapshot %s left by an earlier backup could not be removed (%v); the agent tries again and the dashboard lists it until it is gone", n, err))
				}
			}
		}
		snap = snapPrefix + strconv.FormatInt(time.Now().Unix(), 10)
		// Recorded before it exists: a crash or cancel during the creation
		// leaves a record the janitor finds it by (S-1).
		leftover.Add(ctx, snapshotItem(g, snap))
		args := []string{"snapshot", strconv.Itoa(g.VMID), snap, "--description", "Temporary snapshot for a BackupZit backup; removed automatically"}
		if g.Type == "qemu" {
			args = append(args, "--vmstate", "0")
		}
		frozen := running && g.Type == "qemu" && agentRunning(ctx, g.VMID)
		if running && g.Type == "qemu" {
			// Changed block tracking starts just before the snapshot.
			var keys []string
			for _, d := range disks {
				sid, vol, _ := strings.Cut(d.Volume, ":")
				if !d.CloudInit && cbtStorage(stores[sid], vol) {
					keys = append(keys, d.Key)
				}
			}
			var terr error
			if trk, terr = startTracking(ctx, g.VMID, keys, run.log); terr != nil {
				run.log("no changed block tracking for this VM; its disks are read completely", "vmid", g.VMID, "err", terr)
				trk = nil
			}
		}
		removeSnap := func(waits []time.Duration) {
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Minute)
			defer cancel()
			forced, err := removeGuestSnapshot(cctx, g, snap, waits)
			switch {
			case err != nil:
				warns = append(warns, fmt.Sprintf("the backup snapshot %s of guest %d could not be removed (%v); the agent tries again and the dashboard lists it until it is gone", snap, g.VMID, err))
			case forced:
				warns = append(warns, fmt.Sprintf("the backup snapshot %s of guest %d was removed only with --force", snap, g.VMID))
			}
		}
		if _, err := command(ctx, guestTool(g.Type), args...); err != nil {
			// A failed or cancelled creation can leave the snapshot (or a
			// half-made one, snapstate prepare) in the configuration.
			removeSnap(nil)
			return nil, trk, warns, fmt.Errorf("create snapshot: %w", err)
		}
		trk.verify(ctx)
		defer removeSnap(leftover.RunWaits)
		switch {
		case !running:
			gi.Consistency = "snapshot of the stopped guest"
		case g.Type == "lxc":
			gi.Consistency = "snapshot of the running container"
		case frozen:
			gi.Consistency = "snapshot, file systems frozen by the QEMU guest agent"
		default:
			gi.Consistency = "crash-consistent snapshot (no QEMU guest agent running in the VM)"
		}
	default:
		gi.Consistency = "stopped guest, disks read directly"
		if g.Template {
			gi.Consistency = "template, disks read directly"
		} else {
			// Without a snapshot nothing holds the disks still: HA, onboot
			// or a user could start the guest during the read and the image
			// would be torn. Proxmox VE's backup lock refuses that start, as
			// with vzdump (M-15).
			if err := lockGuest(ctx, g); err != nil {
				return nil, nil, warns, err
			}
			defer unlockGuest(g)
			if guestRunning(ctx, g) {
				return nil, nil, warns, errors.New("the guest was started before its disks could be read; run the backup again")
			}
			defer func() {
				if err == nil && guestRunning(ctx, g) {
					err = errors.New("the guest was started while its disks were read: this backup could be torn, run it again")
				}
			}()
		}
	}

	for _, d := range disks {
		if d.CloudInit {
			// Regenerated from the configuration on restore.
			continue
		}
		sid, vol, _ := strings.Cut(d.Volume, ":")
		st := stores[sid]
		if isFilesVolume(st, vol) {
			gd, vwarns, err := run.backupVolumeFiles(ctx, r, g, d, st, vol, snap)
			warns = append(warns, vwarns...)
			if err != nil {
				return nil, trk, warns, fmt.Errorf("%s (%s): %w", d.Key, d.Volume, err)
			}
			gi.Disks = append(gi.Disks, gd)
			continue
		}
		var src *source
		switch {
		case view != nil && d.Key == "tpmstate0":
			// Written by a process of its own beside QEMU.
			if src, err = openLive(ctx, st, vol, d.Volume); err == nil {
				src, err = settledSource(ctx, src)
			}
		case view != nil:
			src, err = view.source(ctx, d.Key)
		case snap != "":
			src, err = openSnapshot(ctx, st, vol, d.Volume, snap)
		default:
			src, err = openLive(ctx, st, vol, d.Volume)
		}
		if err != nil {
			return nil, trk, warns, fmt.Errorf("%s (%s): %w", d.Key, d.Volume, err)
		}
		model := fmt.Sprintf("%s/%d %s %s", g.Type, g.VMID, d.Key, d.Volume)
		img, err := run.imageGuestDisk(ctx, r, src, len(sn.Images), model, trk, d.Key, run.prev[fmt.Sprintf("%d/%s", g.VMID, d.Key)])
		src.close()
		if err != nil {
			return nil, trk, warns, fmt.Errorf("%s (%s): %w", d.Key, d.Volume, err)
		}
		sn.Images = append(sn.Images, img)
		gd := repo.GuestDisk{
			Key: d.Key, Volume: d.Volume, Storage: sid, Format: volumeFormat(vol), Size: img.Size, Image: len(sn.Images) - 1,
		}
		if trk.tracking(d.Key) {
			gd.ChangeID = trk.name
		}
		gi.Disks = append(gi.Disks, gd)
	}
	if len(gi.Disks) == 0 {
		warns = append(warns, "has no disks to back up; only the configuration was saved")
	}
	return gi, trk, warns, nil
}

// backupVolumeFiles stores a container's ZFS subvolume as files.
func (run guestRun) backupVolumeFiles(ctx context.Context, r *repo.Repository, g Guest, d diskEntry, st storage, vol, snap string) (repo.GuestDisk, []string, error) {
	sid, _, _ := strings.Cut(d.Volume, ":")
	size, _ := parseSize(optValue(d.Opts, "size"))
	dir, err := subvolDir(ctx, st, vol, snap)
	if err != nil {
		return repo.GuestDisk{}, nil, err
	}
	path := volumePathInTree(g.Type, g.VMID, d.Key)
	n, vst, err := run.archiveVolume(ctx, r, dir, d.Key, path)
	if err != nil {
		return repo.GuestDisk{}, nil, err
	}
	// The quota was counted for progress; the files are what was there.
	if size > vst.Bytes {
		run.progress(size - vst.Bytes)
	}
	run.volumes[path] = n
	run.log("stored container volume as files", "vmid", g.VMID, "key", d.Key, "files", vst.Files, "unchanged", vst.FilesSkipped, "bytes", vst.Bytes)
	return repo.GuestDisk{
		Key: d.Key, Volume: d.Volume, Storage: sid, Format: "subvol", Size: size,
		Image: -1, Path: path, Bytes: vst.Bytes,
	}, volumeErrors(d.Key, dir, vst.Errors), nil
}

// imageGuestDisk stores a disk: only the areas changed since the previous
// backup when its bitmap is still there, otherwise the whole disk.
func (run guestRun) imageGuestDisk(ctx context.Context, r *repo.Repository, src *source, number int, model string, trk *tracker, key string, prev diskimg.Previous) (repo.DiskImage, error) {
	read := func(n uint64) { *run.read += n; run.progress(n) }
	if trk.tracking(key) && prev.Image != nil && prev.ChangeID != "" {
		areas, size, err := trk.changes(ctx, key, prev.ChangeID)
		if err == nil && prev.Image.Size != size {
			// A resized disk is read completely: whether QEMU keeps the dirty
			// bitmap of the old part across a resize is not checked here.
			err = fmt.Errorf("the disk size changed from %d to %d bytes", prev.Image.Size, size)
		}
		if err == nil {
			img, n, err := imageDiskAreas(ctx, r, src, size, areas, prev.Image, number, model, read)
			if err == nil {
				run.progress(size - min(n, size)) // the rest came from the previous backup
				return img, nil
			}
			if ctx.Err() != nil || src.reader != nil { // a view is read only once
				return img, err
			}
			run.log("changed blocks could not be used; the disk is read completely", "disk", model, "err", err)
		} else {
			run.log("no changed blocks for this disk; it is read completely", "disk", model, "err", err)
		}
	}
	return imageDisk(ctx, r, src, number, model, read)
}

// cleanConfig keeps the main configuration section without the snapshot
// reference and lock.
func cleanConfig(conf string) string {
	var b strings.Builder
	for _, line := range strings.Split(mainSection(conf), "\n") {
		if strings.HasPrefix(line, "parent:") || strings.HasPrefix(line, "lock:") {
			continue
		}
		if line == "" {
			continue
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

// guestRunning asks the guest's own tool whether it runs: the cluster
// resource list is a cache that lags for some seconds, e.g. right after a
// migration or a resume from hibernation.
// When it does not answer, the list counts; whoever must know for sure asks
// guestState.
func guestRunning(ctx context.Context, g Guest) bool {
	on, err := guestState(ctx, g)
	if err != nil {
		return g.Status == "running"
	}
	return on
}

// guestState is guestRunning with an error when nobody knows.
func guestState(ctx context.Context, g Guest) (running bool, err error) {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := command(cctx, guestTool(g.Type), "status", strconv.Itoa(g.VMID))
	if err != nil {
		return false, err
	}
	s, ok := strings.CutPrefix(strings.TrimSpace(string(out)), "status:")
	if !ok {
		return false, fmt.Errorf("unexpected answer %.100q", out)
	}
	return strings.TrimSpace(s) == "running", nil
}

func agentRunning(ctx context.Context, vmid int) bool {
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err := command(cctx, "qm", "agent", strconv.Itoa(vmid), "ping")
	return err == nil
}

// source is a readable disk: a snapshot device or file, or a reader.
type source struct {
	path    string
	reader  io.ReaderAt // instead of path
	size    uint64      // of reader
	cleanup []func()
}

// open returns the disk with its size; closing it leaves the source as it is.
func (s *source) open() (f io.ReaderAt, size uint64, done func(), err error) {
	if s.reader != nil {
		return s.reader, s.size, func() {}, nil
	}
	file, err := os.Open(s.path)
	if err != nil {
		return nil, 0, nil, err
	}
	end, err := file.Seek(0, io.SeekEnd)
	if err != nil {
		_ = file.Close()
		return nil, 0, nil, fmt.Errorf("size of %s: %w", s.path, err)
	}
	return file, uint64(end), func() { _ = file.Close() }, nil // #nosec G115 -- disk sizes are below 2^63
}

func (s *source) close() {
	for i := len(s.cleanup) - 1; i >= 0; i-- {
		s.cleanup[i]()
	}
}

func bg() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 2*time.Minute)
}

// openSnapshot makes the snapshot of a volume readable.
func openSnapshot(ctx context.Context, st storage, vol, volid, snap string) (*source, error) {
	switch st.Type {
	case "lvmthin":
		vg := st.Props["vgname"]
		lv := "snap_" + vol + "_" + snap
		if _, err := command(ctx, "lvchange", "-ay", "-Ky", vg+"/"+lv); err != nil {
			return nil, err
		}
		s := &source{path: "/dev/" + vg + "/" + lv}
		s.cleanup = append(s.cleanup, func() { c, cancel := bg(); defer cancel(); _, _ = command(c, "lvchange", "-an", vg+"/"+lv) })
		if err := waitPath(ctx, s.path); err != nil {
			s.close()
			return nil, err
		}
		return s, nil
	case "zfspool":
		ds := zfsDataset(st, vol)
		prev, _ := command(ctx, "zfs", "get", "-H", "-o", "value,source", "snapdev", ds)
		if _, err := command(ctx, "zfs", "set", "snapdev=visible", ds); err != nil {
			return nil, err
		}
		s := &source{path: "/dev/zvol/" + ds + "@" + snap}
		s.cleanup = append(s.cleanup, func() {
			c, cancel := bg()
			defer cancel()
			f := strings.Fields(string(prev))
			if len(f) == 2 && f[1] == "local" {
				_, _ = command(c, "zfs", "set", "snapdev="+f[0], ds)
			} else {
				_, _ = command(c, "zfs", "inherit", "snapdev", ds)
			}
		})
		if err := waitPath(ctx, s.path); err != nil {
			s.close()
			return nil, err
		}
		return s, nil
	case "rbd":
		args := append([]string{"map", "--read-only"}, rbdArgs(st)...)
		args = append(args, rbdImage(st, vol)+"@"+snap)
		out, err := command(ctx, "rbd", args...)
		if err != nil {
			return nil, err
		}
		dev := strings.TrimSpace(string(out))
		s := &source{path: dev}
		s.cleanup = append(s.cleanup, func() { c, cancel := bg(); defer cancel(); _, _ = command(c, "rbd", "unmap", dev) })
		return s, nil
	default: // file based: qcow2 internal snapshot, or a file of its own
		file, err := volumePath(ctx, volid)
		if err != nil {
			return nil, err
		}
		if own := chainSnapshot(file, snap); own != "" {
			return nbdConnect(ctx, own, volumeFormat(vol), "")
		}
		return nbdConnect(ctx, file, volumeFormat(vol), snap)
	}
}

// chainSnapshot is the file of a snapshot on a storage with "snapshots as
// volume chains" (Proxmox VE 9): the disk goes on in a new file and the
// snapshot is the old one beside it, renamed. It is "" for a snapshot inside
// the disk's own file.
func chainSnapshot(file, snap string) string {
	own := filepath.Join(filepath.Dir(file), "snap-"+snap+"-"+filepath.Base(file))
	if _, err := os.Stat(own); err != nil {
		return ""
	}
	return own
}

// openLive opens a volume of a stopped guest.
func openLive(ctx context.Context, st storage, vol, volid string) (*source, error) {
	var undo []func()
	switch st.Type {
	case "lvmthin":
		vg := st.Props["vgname"]
		_, _ = command(ctx, "lvchange", "-ay", vg+"/"+vol)
	case "lvm":
		// Proxmox VE itself activates it, with the volumes a qcow2 disk builds
		// on, and lets go of what this node did not use before: on a shared SAN
		// the guest may start on another node next.
		active, _ := command(ctx, "lvs", "--noheadings", "-o", "lv_active", st.Props["vgname"]+"/"+vol)
		if _, err := command(ctx, "perl", "-e", volumesScript, "activate", volid); err != nil {
			return nil, err
		}
		if strings.TrimSpace(string(active)) != "active" {
			undo = append(undo, func() {
				c, cancel := bg()
				defer cancel()
				_, _ = command(c, "perl", "-e", volumesScript, "deactivate", volid)
			})
		}
	case "rbd":
		args := append([]string{"map", "--read-only"}, rbdArgs(st)...)
		args = append(args, rbdImage(st, vol))
		out, err := command(ctx, "rbd", args...)
		if err != nil {
			return nil, err
		}
		dev := strings.TrimSpace(string(out))
		s := &source{path: dev}
		s.cleanup = append(s.cleanup, func() { c, cancel := bg(); defer cancel(); _, _ = command(c, "rbd", "unmap", dev) })
		return s, nil
	}
	s := &source{cleanup: undo}
	p, err := volumePath(ctx, volid)
	if err == nil {
		if f := volumeFormat(vol); f == "qcow2" || f == "vmdk" {
			var img *source
			if img, err = nbdConnect(ctx, p, f, ""); err == nil {
				s.path, s.cleanup = img.path, append(s.cleanup, img.cleanup...)
			}
		} else if err = waitPath(ctx, p); err == nil {
			s.path = p
		}
	}
	if err != nil {
		s.close()
		return nil, err
	}
	return s, nil
}

// volumesScript activates or deactivates a volume like Proxmox VE does.
const volumesScript = `use strict; use warnings; use PVE::Storage;
my ($what, $volid) = @ARGV; my $cfg = PVE::Storage::config();
if ($what eq 'activate') { PVE::Storage::activate_volumes($cfg, [$volid]) } else { PVE::Storage::deactivate_volumes($cfg, [$volid]) }`

func volumePath(ctx context.Context, volid string) (string, error) {
	out, err := command(ctx, "pvesm", "path", volid)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// rbdImage returns the Ceph RBD image of a volume.
func rbdImage(st storage, vol string) string {
	vol = volumeName(vol)
	pool := st.Props["pool"]
	if pool == "" {
		pool = "rbd"
	}
	if ns := st.Props["namespace"]; ns != "" {
		return pool + "/" + ns + "/" + vol
	}
	return pool + "/" + vol
}

func rbdArgs(st storage) []string {
	if st.Props["monhost"] == "" {
		return nil // hyper-converged Ceph: /etc/ceph/ceph.conf
	}
	user := st.Props["username"]
	if user == "" {
		user = "admin"
	}
	mon := strings.Join(strings.FieldsFunc(st.Props["monhost"], func(r rune) bool { return r == ' ' || r == ';' || r == ',' }), ",")
	return []string{"-m", mon, "--id", user, "--keyring", filepath.Join(ConfigDir, "priv", "ceph", st.ID+".keyring")}
}

// nbdConnect exposes an image file (optionally an internal snapshot of it)
// as a read-only /dev/nbdN device with qemu-nbd.
func nbdConnect(ctx context.Context, file, format, snap string) (*source, error) {
	_, _ = command(ctx, "modprobe", "nbd", "max_part=0")
	for i := 0; i < 64; i++ {
		dev := fmt.Sprintf("/dev/nbd%d", i)
		sys := fmt.Sprintf("/sys/block/nbd%d", i)
		if _, err := os.Stat(sys); err != nil {
			break
		}
		if _, err := os.Stat(sys + "/pid"); err == nil {
			continue // in use
		}
		if _, err := command(ctx, "qemu-nbd", nbdArgs(ctx, file, format, snap, dev)...); err != nil {
			if strings.Contains(err.Error(), "busy") || strings.Contains(err.Error(), "in use") {
				continue
			}
			return nil, err
		}
		s := &source{path: dev}
		s.cleanup = append(s.cleanup, func() { c, cancel := bg(); defer cancel(); _, _ = command(c, "qemu-nbd", "--disconnect", dev) })
		// Wait until the kernel sees the size.
		deadline := time.Now().Add(15 * time.Second)
		for {
			b, _ := os.ReadFile(sys + "/size") // #nosec G304 -- Proxmox VE configuration files and the agent's work files
			if n, _ := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64); n > 0 {
				return s, nil
			}
			if time.Now().After(deadline) {
				s.close()
				return nil, fmt.Errorf("%s did not become ready", dev)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	return nil, errors.New("no free /dev/nbd device")
}

// nbdArgs are the qemu-nbd arguments to export file read-only while the VM
// may have it open. qemu-nbd of QEMU 11 (Proxmox VE 9) has no
// --force-share any more; the image options turn the file lock off instead.
func nbdArgs(ctx context.Context, file, format, snap, dev string) []string {
	args := []string{"--read-only", "--connect", dev}
	if snap != "" {
		args = append(args, "--load-snapshot", snap)
	}
	if help, _ := command(ctx, "qemu-nbd", "--help"); strings.Contains(string(help), "--force-share") {
		return append(args, "--force-share", "--format", format, file)
	}
	driver := "file"
	if fi, err := os.Stat(file); err == nil && fi.Mode()&os.ModeDevice != 0 {
		driver = "host_device" // qcow2 on a logical volume
	}
	opts := "driver=" + format + ",file.driver=" + driver + ",file.filename=" + strings.ReplaceAll(file, ",", ",,") + ",file.locking=off"
	return append(args, "--image-opts", opts)
}

// imageDisk stores a disk block by block. All-zero blocks are recorded as
// null IDs and not stored.
func imageDisk(ctx context.Context, r *repo.Repository, src *source, number int, model string, progress func(uint64)) (repo.DiskImage, error) {
	f, size, done, err := src.open()
	if err != nil {
		return repo.DiskImage{}, err
	}
	defer done()
	if size == 0 {
		return repo.DiskImage{}, fmt.Errorf("%s is empty", src.path)
	}
	return diskimg.Store(ctx, r, f, size, number, model, "snapshot", progress)
}

// imageDiskAreas stores a disk reading only areas; the rest comes from
// prev. It returns how many bytes it read.
func imageDiskAreas(ctx context.Context, r *repo.Repository, src *source, size uint64, areas []diskimg.Area, prev *repo.DiskImage,
	number int, model string, progress func(uint64)) (repo.DiskImage, uint64, error) {
	f, end, done, err := src.open()
	if err != nil {
		return repo.DiskImage{}, 0, err
	}
	defer done()
	if end != size {
		return repo.DiskImage{}, 0, fmt.Errorf("the snapshot has %d bytes, the running disk %d", end, size)
	}
	var n uint64
	img, err := diskimg.StoreAreas(ctx, r, f, size, areas, prev, number, model, "snapshot", func(k uint64) { n += k; progress(k) })
	return img, n, err
}

// configuredSize sums the disk sizes in a guest's configuration.
func configuredSize(g Guest) uint64 {
	p, err := configPath(g.Type, g.VMID)
	if err != nil {
		return g.MaxDisk
	}
	b, err := os.ReadFile(p) // #nosec G304 -- Proxmox VE configuration files and the agent's work files
	if err != nil {
		return g.MaxDisk
	}
	disks, _ := configDisks(g.Type, string(b))
	var n uint64
	for _, d := range disks {
		if !d.CloudInit {
			s, _ := parseSize(optValue(d.Opts, "size"))
			n += s
		}
	}
	return n
}

// lockGuest sets Proxmox VE's backup lock on a guest (qm/pct set --lock
// backup): while it is set the guest cannot be started. A guest that is
// already locked (another backup, a migration) is not read.
func lockGuest(ctx context.Context, g Guest) error {
	if err := setLock(ctx, g, guestTool(g.Type), "set", strconv.Itoa(g.VMID), "--lock", "backup"); err != nil {
		if strings.Contains(err.Error(), "locked (backup)") {
			// Proxmox VE's own backups (vzdump) use the same lock: the agent
			// removes only one its ledger says it set (CleanLeftovers); the
			// message names the way out for any other (M-N11).
			return fmt.Errorf("guest %d already has the backup lock: if no backup of it is running (BackupZit or vzdump), it may be left over from an interrupted run (agent crash, power loss); the agent removes a lock it set itself within 15 minutes, `%s unlock %d` removes any other: %w", g.VMID, guestTool(g.Type), g.VMID, err)
		}
		return fmt.Errorf("lock the guest for the backup (is it locked by another operation?): %w", err)
	}
	return nil
}

// setLock runs the command that sets the backup lock of g. The lock is in the
// ledger before it exists, so a crash at any moment leaves a record the janitor
// removes it by (S-2), and a cancelled run does not cut the command off: it ends
// within seconds, and the caller sees the cancel afterwards. A refused
// command set nothing (the lock may be vzdump's): then the record goes again,
// unless an earlier run left it.
func setLock(ctx context.Context, g Guest, name string, args ...string) error {
	it := lockItem(g)
	known := slices.ContainsFunc(leftover.List(), func(x leftover.Item) bool { return x.Key() == it.Key() })
	leftover.Add(ctx, it)
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	_, err := command(cctx, name, args...)
	if err == nil || known {
		return err
	}
	// Proxmox VE says "is locked" when somebody else had it. After any other
	// failure (a time limit) the lock may be set: then it is ours.
	conf, ok, cerr := guestConf(g)
	if strings.Contains(err.Error(), "is locked") || cerr == nil && (!ok || configLock(conf) != "backup") {
		leftover.Done(it)
	}
	return err
}

// unlockGuest removes the backup lock again.
func unlockGuest(g Guest) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_, err := command(ctx, guestTool(g.Type), "unlock", strconv.Itoa(g.VMID))
	conf, ok, cerr := guestConf(g)
	switch {
	case cerr == nil && (!ok || configLock(conf) != "backup"):
		leftover.Done(lockItem(g))
	case err != nil:
		leftover.Failed(lockItem(g), err)
	default:
		leftover.Failed(lockItem(g), cerr)
	}
}
