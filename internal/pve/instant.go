package pve

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/leftover"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/vmlock"
)

// Instant recovery: a VM is started directly from a backup. An NBD server
// (backupzit-agent nbd-serve, run as its own systemd unit) serves the
// backed-up disks read-only on a unix socket; each VM disk is a qcow2
// overlay on the "backupzit-instant" directory storage whose backing file
// is that NBD disk, so the VM boots in seconds and its writes stay local.
// Finish moves the disks to their final storage while the VM runs
// (qm disk move); Discard deletes the VM.

const InstantStorage = "backupzit-instant"

// Folders of this node (tests replace them).
var (
	instantDir = "/var/lib/backupzit-instant"
	// InstantRunDir holds the NBD sockets and the credentials of the units.
	InstantRunDir = "/run/backupzit-instant"
)

// InstantUnit is the systemd unit serving the disks of instant VM vmid.
func InstantUnit(vmid int) string { return fmt.Sprintf("backupzit-instant-%d", vmid) }

// InstantSocket is the NBD socket of instant VM vmid.
func InstantSocket(vmid int) string {
	return filepath.Join(InstantRunDir, fmt.Sprintf("%d.sock", vmid))
}

// InstantOptions start an instant recovery.
type InstantOptions struct {
	VMID    int    // guest in the backup
	NewVMID int    // -1: next free ID; 0: the original ID (only if it is free)
	Name    string // optional
	Start   bool
	// Isolated disconnects the network cards (boot tests).
	Isolated bool
	// KeepHostKeys keeps the settings that act on the host also on another
	// node than the backup's (B4), or when the guest no longer has them.
	KeepHostKeys bool
	// ServeCommand starts the NBD server unit for the new VM ID and the
	// socket path; it must return once the unit was started.
	ServeCommand func(ctx context.Context, vmid int, socket string) error
	Log          func(msg string, args ...any)
	// A boot test: mark is put into the VM's description, and held is called
	// with the VM's ID before anything of it exists.
	mark string
	held func(vmid int)
}

// ensureInstantStorage makes the directory storage for overlays usable on this
// node. The storages of a cluster are one list: when another node added it for
// itself, this node joins the nodes it is for.
func ensureInstantStorage(ctx context.Context, node string) error {
	if err := os.MkdirAll(instantDir, 0o700); err != nil {
		return err
	}
	for attempt := 0; ; attempt++ {
		stores, err := readStorage()
		if err != nil {
			return err
		}
		st, ok := stores[InstantStorage]
		switch {
		case ok && !st.has("images"):
			return fmt.Errorf("storage %s exists but does not hold VM disks", InstantStorage)
		case ok && st.usable(node):
			return nil
		case ok && st.disabled():
			return fmt.Errorf("storage %s is disabled; enable it (Datacenter → Storage) and try again", InstantStorage)
		case attempt == 3: // another node changed the list each time
			return fmt.Errorf("storage %s could not be made available on node %s; add the node to it (Datacenter → Storage)", InstantStorage, node)
		case ok:
			_, err = command(ctx, "pvesm", "set", InstantStorage, "--nodes", st.Props["nodes"]+","+node)
		default:
			_, err = command(ctx, "pvesm", "add", "dir", InstantStorage, "--path", instantDir, "--content", "images", "--nodes", node)
			if err != nil {
				// Added by another node just now?
				if again, rerr := readStorage(); rerr == nil && again[InstantStorage].ID != "" {
					continue
				}
			}
		}
		if err != nil {
			return err
		}
	}
}

// InstantStart creates and (with Start) starts a VM that runs from the backup.
func InstantStart(ctx context.Context, sn *repo.Snapshot, opts InstantOptions) (*RestoreResult, error) {
	if opts.Log == nil {
		opts.Log = func(string, ...any) {}
	}
	if err := checkNewName(opts.Name); err != nil {
		return nil, err
	}
	g, err := FindGuest(sn, opts.VMID)
	if err != nil {
		return nil, err
	}
	if g.Type != "qemu" {
		return nil, errors.New("instant recovery is available for VMs, not for containers")
	}
	// The ID is held from the start: the disk server, the folder of the disks
	// and, after a boot test, the deletion of the VM all go by it.
	target := opts.NewVMID
	if target == 0 {
		target = g.VMID
	}
	var held *reservation
	var unlockVM func()
	if target < 0 {
		target, unlockVM, held, err = takeNextID(ctx, g.Type)
	} else {
		unlockVM, err = vmlock.Lock(ctx, vmLockKey(target))
	}
	if err != nil {
		return nil, err
	}
	defer unlockVM()
	defer func() { held.release() }() // nothing once the VM has its configuration
	inv, err := GetInventory(ctx)
	if err != nil {
		return nil, err
	}
	clone := false
	for _, x := range inv.Guests {
		// An ID from nextid is free; the cluster list can still show a guest just removed.
		if x.VMID == target && opts.NewVMID >= 0 {
			return nil, fmt.Errorf("guest %d exists; instant recovery creates a new guest", target)
		}
		// The target itself is only this reservation (or a guest just removed).
		clone = clone || x.VMID == g.VMID && x.VMID != target
	}
	if held == nil {
		if held, err = reserveID(inv.Node, g.Type, target); errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("guest %d exists; instant recovery creates a new guest", target)
		} else if err != nil {
			return nil, err
		}
	}
	if opts.held != nil {
		opts.held(target)
	}
	if err := ensureInstantStorage(ctx, inv.Node); err != nil {
		return nil, fmt.Errorf("storage for instant recovery: %w", err)
	}
	if err := os.MkdirAll(InstantRunDir, 0o700); err != nil {
		return nil, err
	}
	sock := InstantSocket(target)
	_ = os.Remove(sock)
	opts.Log("starting the disk server", "vmid", target, "socket", sock)
	ok := false
	defer func() {
		if !ok {
			endInstantServer(context.Background(), target, false)
		}
	}()
	if err := opts.ServeCommand(ctx, target, sock); err != nil {
		return nil, fmt.Errorf("start the disk server: %w", err)
	}
	for i := 0; i < 100; i++ {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if _, err := os.Stat(sock); err != nil {
		return nil, errors.New("the disk server did not start (journalctl -u " + InstantUnit(target) + ")")
	}
	res := &RestoreResult{VMID: target, Type: g.Type, Name: g.Name, Node: inv.Node}
	dir := filepath.Join(instantDir, "images", strconv.Itoa(target))
	if err := os.MkdirAll(dir, 0o755); err != nil { // #nosec G301 -- folder of restored or copied files, like the original
		return nil, err
	}
	defer func() {
		if !ok {
			_ = os.RemoveAll(dir)
		}
	}()
	newVol := map[string]string{}
	for i, d := range g.Disks {
		backing := "nbd+unix:///" + d.Key + "?socket=" + sock
		if d.Key == "efidisk0" || d.Key == "tpmstate0" {
			// Firmware variables and TPM state are tiny and used as flash or
			// by swtpm, which need plain files: copy them.
			file := fmt.Sprintf("vm-%d-disk-%d.raw", target, i)
			p := filepath.Join(dir, file)
			if _, err := command(ctx, "qemu-img", "convert", "-f", "raw", "-O", "raw", backing, p); err != nil {
				return nil, fmt.Errorf("%s: copy: %w", d.Key, err)
			}
			if d.Key == "efidisk0" {
				// OVMF needs the variable store at its exact size.
				if err := os.Truncate(p, efiVarsSize(g.Config)); err != nil {
					return nil, err
				}
			}
			newVol[d.Key] = InstantStorage + ":" + strconv.Itoa(target) + "/" + file
			res.Disks = append(res.Disks, d.Key+" → "+newVol[d.Key]+" (copied)")
			continue
		}
		file := fmt.Sprintf("vm-%d-disk-%d.qcow2", target, i)
		if _, err := command(ctx, "qemu-img", "create", "-q", "-f", "qcow2", "-F", "raw", "-b", backing,
			filepath.Join(dir, file), strconv.FormatUint(d.Size, 10)); err != nil {
			return nil, fmt.Errorf("%s: overlay: %w", d.Key, err)
		}
		newVol[d.Key] = InstantStorage + ":" + strconv.Itoa(target) + "/" + file
		res.Disks = append(res.Disks, d.Key+" → "+newVol[d.Key]+" (reads from the backup)")
	}
	conf, cloudInit, notes := restoreConfig(g, newVol, opts.Name, clone, hostRuleFor(g, inv.Node, opts.KeepHostKeys))
	res.Notes = append(res.Notes, notes...)
	res.NewMACs = clone
	if opts.Name != "" {
		res.Name = opts.Name
	}
	about := "BackupZit instant recovery from backup " + sn.ID.Short() + " of " + sn.Time.Local().Format("2006-01-02 15:04") +
		". Finish (move the disks to their storage) or discard it in the BackupZit console."
	if run := leftover.RunOf(ctx); run != 0 {
		about += fmt.Sprintf(" (run %d)", run)
	}
	if opts.mark != "" {
		about = "BackupZit " + opts.mark + " of backup " + sn.ID.Short() + ". It is deleted when the test ends."
	}
	conf = "description: " + about + "\n" + stripDescription(conf)
	if opts.Isolated {
		conf, _ = isolateConfig(conf)
		// Named by the backup: some were left out above already.
		_, left := isolateConfig(mainSection(g.Config))
		res.LeftOut = left
		if len(left) > 0 {
			res.Notes = append(res.Notes, "isolated: left out "+strings.Join(left, ", "))
		}
	}
	if err := held.commit(conf); err != nil {
		return nil, err
	}
	ok = true
	for key, st := range cloudInit {
		if _, err := command(ctx, "qm", "set", strconv.Itoa(target), "--"+key, st+":cloudinit"); err != nil {
			res.Notes = append(res.Notes, fmt.Sprintf("cloud-init drive %s not recreated: %v", key, err))
		}
	}
	if opts.Start {
		if _, err := command(ctx, "qm", "start", strconv.Itoa(target)); err != nil {
			res.Notes = append(res.Notes, "the VM could not be started: "+err.Error())
		} else {
			res.Started = true
		}
	}
	return res, nil
}

func stripDescription(conf string) string {
	var b strings.Builder
	for _, l := range strings.SplitAfter(conf, "\n") {
		if !strings.HasPrefix(l, "description:") && !strings.HasPrefix(l, "#") {
			b.WriteString(l)
		}
	}
	return b.String()
}

// InstantOf says which instant recovery a VM is meant to be of: another one, or a
// boot test, can have got the ID of a VM that was deleted by hand. What is empty
// is not compared.
type InstantOf struct {
	Backup string // full ID
	Run    int64  // the run that started the VM
}

var (
	instantBackup = regexp.MustCompile(`BackupZit instant recovery from backup ([0-9a-f]+)`)
	instantRun    = regexp.MustCompile(`discard it in the BackupZit console\. \(run ([0-9]+)\)`)
)

// other tells whether conf is another guest than the instant VM meant. Notes that
// somebody changed or removed prove nothing.
func (o InstantOf) other(conf string) bool {
	if reserved(conf) {
		return true // a restore or instant recovery that was cut short
	}
	conf = mainSection(conf)
	if strings.Contains(conf, "BackupZit boot test ") {
		return true
	}
	if m := instantBackup.FindStringSubmatch(conf); m != nil && o.Backup != "" && !strings.HasPrefix(o.Backup, m[1]) {
		return true
	}
	m := instantRun.FindStringSubmatch(conf)
	return m != nil && o.Run != 0 && m[1] != strconv.FormatInt(o.Run, 10)
}

// lockInstant takes the lock of an instant VM. It does not wait: the one who
// holds it may run for hours.
func lockInstant(vmid int) (unlock func(), err error) {
	unlock, free := vmlock.TryLock(vmLockKey(vmid))
	if !free {
		return nil, fmt.Errorf("guest %d is in use by a backup or restore of BackupZit right now; try again when that run has ended", vmid)
	}
	return unlock, nil
}

// InstantFinish moves the disks of an instant VM to storage while it runs
// and stops serving the backup.
//
// ErrInstantMoved: none of its disks is on the backup any more.
func InstantFinish(ctx context.Context, vmid int, of InstantOf, storage string, log func(string, ...any)) ([]string, error) {
	unlock, err := lockInstant(vmid)
	if err != nil {
		return nil, err
	}
	defer unlock()
	p, err := configPath("qemu", vmid)
	if err != nil {
		if gone, gerr := guestGone(ctx, vmid); gerr == nil && gone {
			return nil, fmt.Errorf("guest %d: %w; discard it in the console", vmid, ErrInstantGone)
		}
		return nil, fmt.Errorf("guest %d: %w", vmid, err)
	}
	conf, err := os.ReadFile(p) // #nosec G304 -- Proxmox VE configuration files and the agent's work files
	if err != nil {
		return nil, fmt.Errorf("guest %d: %w", vmid, err)
	}
	if of.other(string(conf)) {
		return nil, ErrInstantMoved // its disk server and files are of the other one too
	}
	var notes []string
	moved, kept := 0, 0
	for _, line := range strings.Split(string(conf), "\n") {
		k, v, ok := strings.Cut(line, ":")
		v = strings.TrimSpace(v)
		if !ok || !qemuDiskKey.MatchString(strings.TrimSpace(k)) || !strings.HasPrefix(v, InstantStorage+":") {
			continue
		}
		key := strings.TrimSpace(k)
		vol, _, _ := strings.Cut(v, ",")
		if log != nil {
			log("moving disk", "vmid", vmid, "disk", key, "storage", storage)
		}
		_, err := command(ctx, "qm", "disk", "move", strconv.Itoa(vmid), key, storage, "--delete", "1")
		switch {
		case err == nil:
			moved++
		case strings.HasSuffix(vol, ".qcow2"):
			// This disk still reads from the backup: it must move.
			return notes, fmt.Errorf("move %s to %s: %w", key, storage, err)
		default:
			// Copied firmware variables or TPM state do not depend on the
			// backup; QEMU cannot move them while the VM runs.
			kept++
			notes = append(notes, fmt.Sprintf("%s stays on storage %s; to move it, shut the VM down and run: qm disk move %d %s %s --delete 1", key, InstantStorage, vmid, key, storage))
		}
	}
	if moved == 0 && kept == 0 {
		if !strings.Contains(string(conf), InstantStorage+":") {
			// An earlier finish got this far, but its result never arrived.
			endInstantServer(ctx, vmid, true)
			return nil, ErrInstantMoved
		}
		return nil, fmt.Errorf("guest %d has no disks running from a backup", vmid)
	}
	endInstantServer(ctx, vmid, kept == 0)
	return notes, nil
}

// ErrInstantMoved: no disk of the VM reads from the backup any more (moved
// before, or another VM has the ID now). ErrInstantGone: Proxmox VE knows no
// guest with the ID.
var (
	ErrInstantMoved = errors.New("the VM does not run from a backup any more")
	ErrInstantGone  = errors.New("the VM does not exist any more")
)

// guestGone asks Proxmox VE whether no guest of the node or cluster has the
// ID. A configuration file that is not there proves nothing: the whole folder
// is missing while its file system is not mounted.
func guestGone(ctx context.Context, vmid int) (bool, error) {
	inv, err := GetInventory(ctx)
	if err != nil {
		return false, err
	}
	for _, g := range inv.Guests {
		if g.VMID == vmid {
			return false, nil
		}
	}
	return true, nil
}

// endInstantServer stops the disk server of an instant VM and removes its
// files, with disks also the changes of its disks.
func endInstantServer(ctx context.Context, vmid int, disks bool) {
	_, _ = command(ctx, "systemctl", "stop", InstantUnit(vmid))
	_ = os.Remove(InstantSocket(vmid))
	for _, f := range []string{".env", ".key"} {
		_ = os.Remove(filepath.Join(InstantRunDir, strconv.Itoa(vmid)+f))
	}
	if disks {
		_ = os.RemoveAll(filepath.Join(instantDir, "images", strconv.Itoa(vmid)))
	}
}

// InstantDiscard stops and deletes an instant VM. With ErrInstantGone there
// was none any more, with ErrInstantMoved the VM was left alone.
func InstantDiscard(ctx context.Context, vmid int, of InstantOf) error {
	unlock, err := lockInstant(vmid)
	if err != nil {
		return err
	}
	defer unlock()
	p, err := configPath("qemu", vmid)
	if err != nil {
		if gone, gerr := guestGone(ctx, vmid); gerr == nil && gone {
			endInstantServer(ctx, vmid, true)
			return fmt.Errorf("guest %d: %w", vmid, ErrInstantGone)
		}
		return fmt.Errorf("guest %d: %w", vmid, err)
	}
	conf, err := os.ReadFile(p) // #nosec G304 -- Proxmox VE configuration files and the agent's work files
	if err != nil {
		return fmt.Errorf("guest %d: %w", vmid, err)
	}
	if of.other(string(conf)) { // its disk server and files are of the other one too
		return fmt.Errorf("guest %d: %w", vmid, ErrInstantMoved)
	}
	if !strings.Contains(string(conf), InstantStorage+":") {
		endInstantServer(ctx, vmid, true)
		return fmt.Errorf("guest %d: %w", vmid, ErrInstantMoved)
	}
	return destroyInstant(ctx, vmid)
}

// destroyInstant stops and deletes VM vmid, known to be ours, with its disk
// server and files.
func destroyInstant(ctx context.Context, vmid int) error {
	_, _ = command(ctx, "qm", "stop", strconv.Itoa(vmid))
	if _, err := command(ctx, "qm", "destroy", strconv.Itoa(vmid), "--purge", "1"); err != nil {
		return err
	}
	endInstantServer(ctx, vmid, true)
	return nil
}

// efiVarsSize is the size of the OVMF variable store of a VM configuration.
func efiVarsSize(conf string) int64 {
	for _, l := range strings.Split(conf, "\n") {
		if strings.HasPrefix(l, "efidisk0:") && strings.Contains(l, "efitype=4m") {
			return 540672
		}
	}
	return 131072
}
