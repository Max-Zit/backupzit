package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/imaging"
)

// Job kinds.
const (
	JobFiles  = "files"
	JobImage  = "image"
	JobCopy   = "copy"   // copy of another job's backups
	JobVM     = "vm"     // Proxmox VE virtual machines and containers
	JobSystem = "system" // whole Linux system (files and disk layout)
	JobSQL    = "sql"    // Microsoft SQL Server databases
	JobNAS    = "nas"    // SMB/NFS share read through an agent
	JobM365   = "m365"   // Microsoft 365 mailboxes and OneDrive, read through an agent
	JobGWS    = "gws"    // Google Workspace accounts and shared drives, read through an agent
)

// checkImageSelection validates a disk/partition choice against the
// agent's reported inventory. Without an inventory it cannot check and
// accepts the choice; the agent validates again when the job runs.
func checkImageSelection(a Agent, disk int, parts []int) error {
	disks := a.Disks()
	if len(disks) == 0 {
		return nil
	}
	if disk == imaging.AllDisks {
		if len(parts) > 0 {
			return errors.New("partitions can only be chosen for a single disk")
		}
		for _, d := range disks {
			if imaging.InAllDisks(d) {
				return nil
			}
		}
		return fmt.Errorf("agent %s reports no internal disk with a partition table", a.Hostname)
	}
	for _, d := range disks {
		if d.Number != disk {
			continue
		}
		for _, n := range parts {
			found := false
			for _, p := range d.Partitions {
				found = found || p.Number == n
			}
			if !found {
				return fmt.Errorf("disk %d has no partition %d", disk, n)
			}
		}
		return nil
	}
	return fmt.Errorf("agent %s has no disk %d", a.Hostname, disk)
}

// minImageExcludeVersion is the first agent that leaves disks out of All
// disks (#83); an older one would image every disk.
const minImageExcludeVersion = "0.64.0"

// checkImageExclude normalizes the disks an All disks job of agent a leaves
// out and checks them against its inventory: each must name only one disk,
// and at least one internal disk must stay in the job. A disk that is not
// connected now may stay left out. Without an inventory the agent checks
// when the job runs.
func checkImageExclude(a Agent, keys []imaging.DiskKey) ([]imaging.DiskKey, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	if agentOlder(a, minImageExcludeVersion) {
		return nil, fmt.Errorf("the agent on %s (%s) cannot leave disks out of All disks yet; update it to %s or newer", a.Hostname, a.Version, minImageExcludeVersion)
	}
	var out []imaging.DiskKey
	for _, k := range keys {
		if k = k.Normalize(); !slices.Contains(out, k) {
			out = append(out, k)
		}
	}
	disks := a.Disks()
	if len(disks) == 0 {
		return out, nil
	}
	for _, k := range out {
		var nums []string
		for _, d := range disks {
			if k.Matches(d) {
				nums = append(nums, fmt.Sprint(d.Number))
			}
		}
		if len(nums) > 1 {
			return nil, fmt.Errorf("disks %s of %s cannot be told apart (%s): one of them cannot be left out alone", strings.Join(nums, " and "), a.Hostname, k)
		}
	}
	if c := imaging.ChooseAllDisks(disks, out); len(c.Disks) == 0 {
		return nil, errors.New("leave at least one internal disk in the job")
	}
	return out, nil
}

// diskKeysFromForm reads the disks ticked to be left out (each value the
// JSON of an imaging.DiskKey). A value that cannot be read becomes an empty
// key, which JobOptions.Validate refuses.
func diskKeysFromForm(values []string) []imaging.DiskKey {
	var out []imaging.DiskKey
	for _, v := range values[:min(len(values), maxImageExclude+1)] {
		var k imaging.DiskKey
		if len(v) > 1000 || json.Unmarshal([]byte(v), &k) != nil {
			k = imaging.DiskKey{}
		}
		out = append(out, k.Normalize())
	}
	return out
}

// excludeChoice is a disk an All disks job can leave out, for the job
// pages: Number is its number now (-1: not connected now), Value the form
// value naming it.
type excludeChoice struct {
	Key    imaging.DiskKey
	Number int
	Value  string
	Left   bool // left out by the job
	Usable bool // can be told apart from other disks
	System bool
}

// imageExcludeChoices lists the internal disks of agent a and the disks
// the job leaves out (keys) that are not connected now.
func imageExcludeChoices(a Agent, keys []imaging.DiskKey) []excludeChoice {
	var out []excludeChoice
	seen := make([]bool, len(keys))
	add := func(k imaging.DiskKey, number int, system bool) {
		b, _ := json.Marshal(k)
		c := excludeChoice{Key: k, Number: number, Value: string(b), Usable: k.Usable(), System: system}
		for i, x := range keys {
			if x.Normalize() == k {
				c.Left, seen[i] = true, true
			}
		}
		out = append(out, c)
	}
	for _, d := range a.Disks() {
		if imaging.InAllDisks(d) {
			add(d.Key(), d.Number, d.System)
		}
	}
	for i, k := range keys {
		if !seen[i] {
			add(k.Normalize(), -1, false)
		}
	}
	return out
}

// leftOut keeps the choices the job leaves out.
func leftOut(cs []excludeChoice) []excludeChoice {
	var out []excludeChoice
	for _, c := range cs {
		if c.Left {
			out = append(out, c)
		}
	}
	return out
}

// DescribeImageSelection renders "Disk 0 (whole disk)" or "Disk 0: partitions 1, 3".
func DescribeImageSelection(disk *int, parts []int) string {
	return describeImageSelection(languages[0], disk, parts)
}

func describeImageSelection(l *language, disk *int, parts []int) string {
	if disk == nil {
		return ""
	}
	if *disk == imaging.AllDisks {
		return l.T("All disks")
	}
	if len(parts) == 0 {
		return l.T("Disk %d (whole disk)", *disk)
	}
	s := make([]string, len(parts))
	for i, p := range parts {
		s[i] = fmt.Sprint(p)
	}
	return l.T("Disk %d: partitions %s", *disk, strings.Join(s, ", "))
}

// QueueImageRestore creates a run that writes the image of a backup run
// onto a disk of the given agent. The disk is erased.
// ImageRestoreOptions are the choices of an image restore.
type ImageRestoreOptions struct {
	// Image is the disk of the backup to restore (index; 0 for single-disk backups).
	Image       int
	TargetDisk  int
	KeepOffline bool
	// NewHardware prepares the restored Windows for different hardware;
	// DriverPath lists extra driver folders on the target machine (;).
	NewHardware bool
	DriverPath  string
}

func (s *Store) QueueImageRestore(ctx context.Context, backupRunID, agentID int64, o ImageRestoreOptions) (int64, error) {
	// Not on an agent without root (user mode, #161).
	if err := s.refuseUserMode(ctx, agentID, api.KindImageRestore); err != nil {
		return 0, err
	}
	targetDisk, keepOffline := o.TargetDisk, o.KeepOffline
	if o.NewHardware && keepOffline {
		return 0, errors.New("a disk that stays offline cannot be prepared for new hardware")
	}
	if len(o.DriverPath) > 1000 {
		return 0, errors.New("driver path too long")
	}
	b, err := s.GetRun(ctx, backupRunID)
	if err != nil {
		return 0, err
	}
	if b.Kind != api.KindImageBackup || b.SnapshotID == "" {
		return 0, errors.New("run has no disk image to restore")
	}
	if b.Expired { // L-7: like the other restores
		return 0, errExpiredBackup
	}
	if n := len(imageDetails(b)); o.Image < 0 || (n > 0 && o.Image >= n) {
		return 0, errors.New("choose a disk of the backup to restore")
	}
	a, err := s.GetAgent(ctx, agentID)
	if err != nil {
		return 0, errors.New("unknown agent")
	}
	var identity *imaging.DiskIdentity
	for _, d := range a.Disks() {
		if d.Number != targetDisk {
			continue
		}
		if d.System {
			return 0, fmt.Errorf("disk %d on %s holds the running Windows and cannot be overwritten", targetDisk, a.Hostname)
		}
		id := d.Identity()
		identity = &id
	}
	if identity == nil {
		return 0, fmt.Errorf("disk %d is not in the disk list of %s; reload the page and choose the target disk again", targetDisk, a.Hostname)
	}
	var id int64
	err = s.db.QueryRow(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, repo_url, target_id, snapshot_id, target_disk, keep_offline, new_hardware, driver_path, image_partitions, target_identity)
		VALUES($1,$2,'image-restore','manual',$3,$4,$5,$6,$7,$8,$9,$10,$11) RETURNING id`,
		agentID, b.JobID, b.RepoURL, b.TargetID, b.SnapshotID, targetDisk, keepOffline, o.NewHardware, strings.TrimSpace(o.DriverPath), []int{o.Image}, identity).Scan(&id)
	return id, err
}
