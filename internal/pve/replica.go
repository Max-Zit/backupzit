package pve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/diskimg"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/vmlock"
)

// Replication keeps a stopped copy of a guest (the replica) up to date from
// its backups: the first time the replica is restored like any guest, later
// only the blocks that changed since the backup it holds are written. In a
// disaster the replica is started instead of restoring.

// ReplicaOptions update the replica of one guest.
type ReplicaOptions struct {
	VMID        int    // guest in the backup
	ReplicaVMID int    // 0: create the replica with the next free ID
	Storage     string // for new replicas; "" = the original storage
	// Prev is the backup the replica holds (nil: unknown, write all).
	Prev     *repo.Snapshot
	Log      func(msg string, args ...any)
	Progress func(done, total uint64)
}

// ReplicaResult reports one replica.
type ReplicaResult struct {
	VMID        int      `json:"vmid"`
	ReplicaVMID int      `json:"replica_vmid"`
	Name        string   `json:"name"`
	Created     bool     `json:"created,omitempty"`
	Written     uint64   `json:"written"`
	Notes       []string `json:"notes,omitempty"`
}

func replicaMarker(vmid int) string { return fmt.Sprintf("BackupZit replica of guest %d", vmid) }

// isReplicaOf tells whether a guest's configuration says that it is the
// replica of guest vmid (not of one whose number only begins like it).
func isReplicaOf(conf string, vmid int) bool {
	for _, after := range strings.Split(conf, replicaMarker(vmid))[1:] {
		if after == "" || after[0] < '0' || after[0] > '9' {
			return true
		}
	}
	return false
}

// guestName is the name of a backed-up guest as it may go into a configuration
// of Proxmox VE: unchanged when it is a valid one, else made valid. The backup
// comes from another node, so its content is checked like any input.
func guestName(g *repo.Guest) string {
	if pveNameRe.MatchString(g.Name) {
		return g.Name
	}
	if n := specName(g.Name); n != "" {
		return n
	}
	return "guest-" + strconv.Itoa(g.VMID)
}

// Replicate creates or updates the replica of guest opts.VMID from sn.
func Replicate(ctx context.Context, r *repo.Repository, sn *repo.Snapshot, opts ReplicaOptions) (*ReplicaResult, error) {
	if opts.Log == nil {
		opts.Log = func(string, ...any) {}
	}
	g, err := FindGuest(sn, opts.VMID)
	if err != nil {
		return nil, err
	}
	for _, d := range g.Disks {
		if d.Path != "" {
			// Updating a replica compares disk blocks; these volumes are files.
			return nil, fmt.Errorf("container %d is backed up as files (ZFS subvolume %s): replicas of such containers are not supported yet; restore it instead", g.VMID, d.Key)
		}
	}
	// The update writes the replica's disks: not while a backup of the
	// replica (a job over all guests) holds its snapshot (M-13). Taken
	// before the guest list is read, so a replica started during the wait
	// is seen as running.
	unlockVM := func() {}
	defer func() { unlockVM() }()
	if opts.ReplicaVMID > 0 {
		unlock, err := vmlock.Lock(ctx, vmLockKey(opts.ReplicaVMID))
		if err != nil {
			return nil, err
		}
		unlockVM = unlock
	}
	inv, err := GetInventory(ctx)
	if err != nil {
		return nil, err
	}
	res := &ReplicaResult{VMID: g.VMID, ReplicaVMID: opts.ReplicaVMID, Name: guestName(g) + "-replica"}
	var existing *Guest
	if opts.ReplicaVMID > 0 {
		for i, x := range inv.Guests {
			if x.VMID == opts.ReplicaVMID {
				existing = &inv.Guests[i]
			}
		}
	}
	if existing == nil {
		newID := -1
		if opts.ReplicaVMID > 0 {
			newID = opts.ReplicaVMID // was deleted: create it again with its ID
			res.Notes = append(res.Notes, fmt.Sprintf("replica %d did not exist and was created again", opts.ReplicaVMID))
		}
		opts.Log("creating replica", "vmid", g.VMID)
		// Restore locks the new guest itself (vmlock is not reentrant).
		unlockVM()
		unlockVM = func() {}
		rr, err := Restore(ctx, r, sn, RestoreOptions{VMID: g.VMID, NewVMID: newID, Name: res.Name, Storage: opts.Storage, Progress: opts.Progress, Log: opts.Log})
		if err != nil {
			return nil, err
		}
		res.ReplicaVMID, res.Created, res.Written = rr.VMID, true, rr.Bytes
		res.Notes = append(res.Notes, rr.Notes...)
		if err := markReplica(g, rr.VMID, sn); err != nil {
			return res, err
		}
		return res, nil
	}
	if existing.Node != inv.Node {
		return nil, fmt.Errorf("replica %d is on node %s; it is updated by the agent on that node", existing.VMID, existing.Node)
	}
	if existing.Status != "stopped" {
		return nil, fmt.Errorf("replica %d is %s (failed over?); it is not updated while it runs — delete it to start replicating again", existing.VMID, existing.Status)
	}
	p, err := configPath(g.Type, existing.VMID)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p) // #nosec G304 -- Proxmox VE configuration files and the agent's work files
	if err != nil {
		return nil, err
	}
	conf := string(b)
	if !isReplicaOf(conf, g.VMID) {
		return nil, fmt.Errorf("guest %d is not the BackupZit replica of guest %d; it is left alone", existing.VMID, g.VMID)
	}
	if strings.Contains(conf, "\n[") || strings.HasPrefix(conf, "[") {
		return nil, fmt.Errorf("replica %d has snapshots; delete them so that it can be updated", existing.VMID)
	}
	stores, err := readStorage()
	if err != nil {
		return nil, err
	}
	// Asked before anything is changed: the cluster list above lags some seconds.
	if on, err := guestState(ctx, *existing); err != nil {
		return nil, fmt.Errorf("replica %d: is it running? %w", existing.VMID, err)
	} else if on {
		return nil, errReplicaRuns(existing.VMID)
	}
	// Disks grow before the lock: Proxmox VE resizes no disk of a locked guest.
	vols, sizes := replicaDisks(conf)
	var grow []repo.GuestDisk
	for _, d := range g.Disks {
		if _, ok := vols[d.Key]; !ok {
			continue
		}
		if cur := sizes[d.Key]; cur > 0 && d.Size > cur {
			grow = append(grow, d)
		} else if cur > d.Size {
			return res, fmt.Errorf("%s shrank (%s → %s); delete replica %d to create it again", d.Key, formatSize(cur), formatSize(d.Size), existing.VMID)
		}
	}
	// A VM's disk holds the same as before, only longer. For a stopped container
	// Proxmox VE checks and grows the file system too: then the volume no longer
	// holds the backup, and says so before that begins.
	rewritten := g.Type == "lxc" && len(grow) > 0
	if rewritten {
		if err := os.WriteFile(p, []byte(markReplicaState(conf, unfinishedMark)), 0o640); err != nil { // #nosec G306 G703 -- p is configPath: the Proxmox folder and a guest number; 0640 as Proxmox writes it
			return res, fmt.Errorf("replica %d: clear its state before the update: %w", existing.VMID, err)
		}
	}
	for _, d := range grow {
		opts.Log("growing replica disk", "disk", d.Key, "size", formatSize(d.Size))
		if _, err := command(ctx, guestTool(g.Type), "resize", strconv.Itoa(existing.VMID), d.Key, formatSize(d.Size)); err != nil {
			return res, fmt.Errorf("%s: grow to %s: %w", d.Key, formatSize(d.Size), err)
		}
	}
	// Nothing else keeps somebody from starting the replica, or Proxmox VE from
	// backing it up, while its disks are written for a long time. An agent that
	// is killed leaves the lock in its ledger, and the janitor takes it away.
	if err := lockGuest(ctx, *existing); err != nil {
		return res, fmt.Errorf("replica %d: %w", existing.VMID, err)
	}
	defer unlockGuest(*existing)
	if on, err := guestState(ctx, *existing); err != nil {
		return res, fmt.Errorf("replica %d: is it running? %w", existing.VMID, err)
	} else if on {
		return res, errReplicaRuns(existing.VMID)
	}
	// Read again: until the lock it could be changed.
	if b, err = os.ReadFile(p); err != nil { // #nosec G304 -- Proxmox VE configuration files and the agent's work files
		return res, err
	}
	if conf = string(b); !isReplicaOf(conf, g.VMID) || strings.Contains(conf, "\n[") {
		return res, fmt.Errorf("replica %d was changed while its update began; the next update tries again", existing.VMID)
	}
	vols, _ = replicaDisks(conf)
	var prevGuest *repo.Guest
	if opts.Prev != nil {
		prevGuest, _ = FindGuest(opts.Prev, g.VMID)
	}
	if prevGuest == nil {
		res.Notes = append(res.Notes, "the backup the replica holds is no longer available: all blocks were compared by writing them")
	} else if rewritten {
		prevGuest = nil
		res.Notes = append(res.Notes, "a volume of the container grew, and its file system with it: all blocks were compared by writing them")
	} else if why := replicaDiverged(ctx, conf, opts.Prev.ID.String(), g.Type, existing.VMID); why != "" {
		opts.Log("comparing all blocks of the replica", "replica", existing.VMID, "why", why)
		prevGuest = nil
		res.Notes = append(res.Notes, why+": all blocks were compared by writing them")
	}
	// The state token says the disks hold the backup named in it. It goes
	// before the first write and comes back (markReplica) only once every
	// disk is written: an update cut short by an agent or node crash leaves
	// disks that hold parts of two backups, and the next update must then
	// compare every block (L-N21). Until then a mark says why: StartReplica
	// must not start such a mix without a word.
	if err := os.WriteFile(p, []byte(markReplicaState(conf, unfinishedMark)), 0o640); err != nil { // #nosec G306 G703 -- p is configPath: the Proxmox folder and a guest number; 0640 as Proxmox writes it
		return res, fmt.Errorf("replica %d: clear its state before the update: %w", existing.VMID, err)
	}
	var total, done uint64
	for _, d := range g.Disks {
		total += d.Size
	}
	for _, d := range g.Disks {
		volid, ok := vols[d.Key]
		if !ok {
			res.Notes = append(res.Notes, fmt.Sprintf("disk %s was added after the replica was created and is not replicated; delete replica %d to create it again", d.Key, existing.VMID))
			continue
		}
		if d.Image < 0 || d.Image >= len(sn.Images) {
			return res, fmt.Errorf("%s: image missing in the backup", d.Key)
		}
		sid, _, _ := strings.Cut(volid, ":")
		st, ok := stores[sid]
		if !ok {
			return res, fmt.Errorf("%s: storage %s of the replica is unknown", d.Key, sid)
		}
		var prevImg *repo.DiskImage
		if prevGuest != nil {
			for _, pd := range prevGuest.Disks {
				if pd.Key == d.Key && pd.Image >= 0 && pd.Image < len(opts.Prev.Images) {
					prevImg = &opts.Prev.Images[pd.Image]
				}
			}
		}
		path, cleanup, err := volumeDevice(ctx, st, volid)
		if err != nil {
			return res, fmt.Errorf("%s: %w", d.Key, err)
		}
		f, err := os.OpenFile(path, os.O_WRONLY, 0) // #nosec G304 -- Proxmox VE configuration files and the agent's work files
		if err != nil {
			cleanup()
			return res, err
		}
		opts.Log("updating replica disk", "disk", d.Key, "volume", volid)
		n, err := diskimg.WriteChanges(ctx, r, &sn.Images[d.Image], prevImg, f, func(n uint64) {
			done += n
			if opts.Progress != nil {
				opts.Progress(done, total)
			}
		})
		if err == nil {
			err = f.Sync()
		}
		_ = f.Close()
		cleanup()
		if err != nil {
			return res, fmt.Errorf("%s: %w", d.Key, err)
		}
		res.Written += n
	}
	if err := markReplica(g, existing.VMID, sn); err != nil {
		return res, err
	}
	return res, nil
}

// markReplica describes the replica in its configuration and makes sure it
// never starts with the node.
func markReplica(g *repo.Guest, vmid int, sn *repo.Snapshot) error {
	p, err := configPath(g.Type, vmid)
	if err != nil {
		return err
	}
	b, err := os.ReadFile(p) // #nosec G304 -- Proxmox VE configuration files and the agent's work files
	if err != nil {
		return err
	}
	var out strings.Builder
	out.WriteString("description: " + replicaMarker(g.VMID) + " (" + guestName(g) + "), updated from the backup of " +
		sn.Time.Local().Format("2006-01-02 15:04") + ". Start it only if the original is lost; replication pauses while it runs. " +
		replicaState(sn.ID.String(), time.Now()) + "\n")
	for _, l := range strings.SplitAfter(string(b), "\n") {
		if strings.HasPrefix(l, "description:") || strings.HasPrefix(l, "#") || strings.HasPrefix(l, "onboot:") {
			continue
		}
		out.WriteString(l)
	}
	return os.WriteFile(p, []byte(out.String()), 0o640) // #nosec G306 -- Proxmox guest configuration, 0640 as Proxmox writes it
}

func errReplicaRuns(vmid int) error {
	return fmt.Errorf("replica %d is running (failed over?); it is not updated while it runs — delete it to start replicating again", vmid)
}

// replicaDisks are the volumes and sizes in a guest's configuration, by key.
func replicaDisks(conf string) (vols map[string]string, sizes map[string]uint64) {
	vols, sizes = map[string]string{}, map[string]uint64{}
	for _, line := range strings.Split(conf, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		vol, o, _ := strings.Cut(v, ",")
		vols[k] = strings.TrimPrefix(vol, "volume=")
		for _, x := range strings.Split(o, ",") {
			if sv, ok := strings.CutPrefix(x, "size="); ok {
				sizes[k], _ = parseSize(sv)
			}
		}
	}
	return vols, sizes
}

// ReplicaStart says what is known when a replica is started.
type ReplicaStart struct {
	// Ask: the console can ask its user and start again with Confirmed. An
	// older one cannot: then the replica is started with a warning.
	Ask       bool
	Confirmed bool
}

// ErrReplicaBusy: the replica is in use, and the start changed nothing.
var ErrReplicaBusy = errors.New("the replica was not started")

// StartReplica starts a replica (failover). warning tells that it does not hold
// the data of one backup.
func StartReplica(ctx context.Context, replicaVMID, vmid int, o ReplicaStart) (warning string, err error) {
	unlock, free := vmlock.TryLock(vmLockKey(replicaVMID))
	if !free {
		return "", fmt.Errorf("%w: replica %d is being updated (or backed up) right now; wait until that run has ended, or cancel it, then start the replica", ErrReplicaBusy, replicaVMID)
	}
	defer unlock()
	for _, typ := range []string{"qemu", "lxc"} {
		p, err := configPath(typ, replicaVMID)
		if err != nil {
			continue
		}
		b, err := os.ReadFile(p) // #nosec G304 -- Proxmox VE configuration files and the agent's work files
		if err != nil {
			return "", err
		}
		if !isReplicaOf(string(b), vmid) {
			return "", fmt.Errorf("guest %d is not the replica of guest %d", replicaVMID, vmid)
		}
		switch conf := string(b); {
		case strings.Contains(conf, unfinishedMark):
			warning = fmt.Sprintf("the last update of replica %d was not finished: its disks can hold parts of two backups", replicaVMID)
		case strings.Contains(conf, startedMark):
			warning = fmt.Sprintf("replica %d was started before: it goes on with what it wrote since then, not with the data of the backup", replicaVMID)
		case !stateToken.MatchString(conf): // written by an agent before 0.88
			warning = fmt.Sprintf("replica %d was started before or its last update was not finished: it may not hold the data of one backup", replicaVMID)
		default: // started in Proxmox VE since; a task log that cannot be read stops no failover
			if _, at := readReplicaState(conf); at != 0 {
				if when, err := startedSince(ctx, typ, replicaVMID, at); err == nil && when != "" {
					warning = fmt.Sprintf("replica %d was started before (%s): it goes on with what it wrote since then, not with the data of the backup", replicaVMID, when)
				}
			}
		}
		if warning != "" && o.Ask && !o.Confirmed {
			return "", fmt.Errorf("the replica was not started: %s. To start it all the same, confirm it on the page of the job", warning)
		}
		// An unfinished update stays one: starting the guest does not repair it.
		mark := startedMark
		if strings.Contains(string(b), unfinishedMark) {
			mark = unfinishedMark
		}
		// Once started, its disks no longer hold the backup: the next update
		// compares every block.
		if err := os.WriteFile(p, []byte(markReplicaState(string(b), mark)), 0o640); err != nil { // #nosec G306 G703 -- p is configPath: the Proxmox folder and a guest number; 0640 as Proxmox writes it
			return "", err
		}
		_, err = command(ctx, guestTool(typ), "start", strconv.Itoa(replicaVMID))
		return warning, err
	}
	return "", errors.New("replica " + strconv.Itoa(replicaVMID) + " does not exist on this node")
}

// stateToken records in a replica's description which backup it holds and
// when it was written. A started replica loses it (StartReplica), and so
// does one while an update writes its disks (Replicate), so the next update
// compares every block instead of only the changed ones.
var stateToken = regexp.MustCompile(` ?\[BackupZit state [0-9a-f]+ [0-9]+\]`)

// The marks take the place of the token while a replica does not hold one
// backup. Like the token they have no character that Proxmox VE escapes in
// the notes of a guest.
const (
	unfinishedMark = "[BackupZit update not finished]"
	startedMark    = "[BackupZit replica was started]"
)

// markReplicaState puts mark at the end of the line with the replica's
// description and takes the token or another mark away.
func markReplicaState(conf, mark string) string {
	conf = stateToken.ReplaceAllString(conf, "")
	for _, m := range []string{unfinishedMark, startedMark} {
		conf = strings.ReplaceAll(conf, " "+m, "")
	}
	lines := strings.Split(conf, "\n")
	for i, l := range lines {
		if strings.Contains(l, "BackupZit replica of guest ") {
			lines[i] = strings.TrimRight(l, " \r") + " " + mark
			break
		}
	}
	return strings.Join(lines, "\n")
}

func replicaState(snapshotID string, at time.Time) string {
	return fmt.Sprintf("[BackupZit state %s %d]", snapshotID, at.Unix())
}

// readReplicaState reads the token ("" and 0 without one).
func readReplicaState(conf string) (id string, at int64) {
	if m := stateToken.FindString(conf); m != "" {
		_, _ = fmt.Sscanf(strings.TrimSpace(m), "[BackupZit state %s %d]", &id, &at)
	}
	return id, at
}

// replicaDiverged tells why a replica's disks may no longer hold the backup
// prevID ("" when they do): the state token is missing (started through
// BackupZit, an update cut short, or written by an older version) or names
// another backup, or Proxmox VE started the guest since (for example in its
// web interface), or its task log cannot tell.
func replicaDiverged(ctx context.Context, conf, prevID, typ string, vmid int) string {
	id, at := readReplicaState(conf)
	if id != prevID || at == 0 {
		return "the replica may have been started since its last update"
	}
	started, err := startedSince(ctx, typ, vmid, at)
	if err != nil {
		// Fail closed: a start in the web interface would go unseen, and
		// only the changes would be written over the diverged disks (L-N8).
		return "the Proxmox VE task log could not be read (" + err.Error() + "), so the replica may have been started since its last update"
	}
	if started != "" {
		return "the replica was started " + started + " since its last update"
	}
	return ""
}

// startedSince finds a start task of the guest in the Proxmox VE task log
// after the given time (Unix seconds): "" when there is none, an error when
// the log could not be read.
func startedSince(ctx context.Context, typ string, vmid int, since int64) (string, error) {
	filter := "qmstart"
	if typ == "lxc" {
		filter = "vzstart"
	}
	out, err := command(ctx, "pvesh", "get", "/nodes/"+LocalNode()+"/tasks", "--vmid", strconv.Itoa(vmid),
		"--typefilter", filter, "--since", strconv.FormatInt(since, 10), "--limit", "1", "--output-format", "json")
	if err != nil {
		return "", err
	}
	var tasks []struct {
		Start int64 `json:"starttime"`
	}
	if err := json.Unmarshal(out, &tasks); err != nil {
		return "", fmt.Errorf("unexpected task list: %w", err)
	}
	if len(tasks) == 0 {
		return "", nil
	}
	if tasks[0].Start == 0 {
		return "", errors.New("unexpected task list: a task without a start time")
	}
	if tasks[0].Start < since {
		return "", nil
	}
	return "on " + time.Unix(tasks[0].Start, 0).Local().Format("2006-01-02 15:04"), nil
}
