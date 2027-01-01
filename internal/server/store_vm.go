package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/pve"
)

// PVE decodes the Proxmox VE inventory of an agent on a Proxmox node (nil
// for other agents).
func (a Agent) PVE() *pve.Inventory {
	if len(a.Hypervisor) == 0 {
		return nil
	}
	var inv pve.Inventory
	if json.Unmarshal(a.Hypervisor, &inv) != nil {
		return nil
	}
	return &inv
}

// Platform is "proxmox" or "hyperv" for agents on a hypervisor, "" otherwise.
func (a Agent) Platform() string {
	inv := a.PVE()
	switch {
	case inv == nil:
		return ""
	case inv.Platform == "":
		return "proxmox"
	}
	return inv.Platform
}

// HVCluster is the Hyper-V failover cluster the agent's host is a node of,
// or "".
func (a Agent) HVCluster() string {
	if inv := a.PVE(); inv != nil && inv.Platform == "hyperv" {
		return inv.ClusterName
	}
	return ""
}

// HypervisorLabel names the hypervisor of the agent's machine.
func (a Agent) HypervisorLabel() string {
	if a.Platform() == "hyperv" {
		return "Hyper-V"
	}
	return "Proxmox VE"
}

// LocalGuests lists the guests running on the agent's own node.
func (a Agent) LocalGuests() []pve.Guest {
	inv := a.PVE()
	if inv == nil {
		return nil
	}
	var gs []pve.Guest
	for _, g := range inv.Guests {
		if g.Node == inv.Node {
			gs = append(gs, g)
		}
	}
	return gs
}

// checkVMSelection validates the guests of a VM job: "*" (all guests of
// the node) or guest IDs.
func checkVMSelection(a Agent, vms, exclude []string) error {
	if a.PVE() == nil {
		return fmt.Errorf("%s is not a Proxmox VE node or Hyper-V host (install the BackupZit agent on the hypervisor host)", a.Hostname)
	}
	if len(vms) == 0 {
		return errors.New("choose the virtual machines and containers to back up, or all of them")
	}
	if len(vms) == 1 && vms[0] == "*" {
		for _, x := range exclude {
			if _, err := strconv.Atoi(x); err != nil {
				return fmt.Errorf("invalid guest ID %q", x)
			}
		}
		return nil
	}
	for _, v := range vms {
		if n, err := strconv.Atoi(v); err != nil || n < 100 {
			return fmt.Errorf("invalid guest ID %q", v)
		}
	}
	return nil
}

// DescribeVMSelection renders the guests of a VM job.
func DescribeVMSelection(vms []string) string { return describeVMSelection(languages[0], vms) }

// describeVMSelection renders the guests of a VM job; exclude (optional)
// are the guests an "all VMs" job skips.
func describeVMSelection(l *language, vms []string, exclude ...[]string) string {
	if len(vms) == 1 && vms[0] == "*" {
		if len(exclude) > 0 && len(exclude[0]) > 0 {
			return l.T("All VMs (and containers) on the host except %d", len(exclude[0]))
		}
		return l.T("All VMs (and containers) on the host")
	}
	for _, v := range vms {
		if len(v) >= 10 { // Hyper-V: numbers derived from VM GUIDs
			return l.T("%d selected VMs", len(vms))
		}
	}
	return l.T("Guests %s", strings.Join(vms, ", "))
}

// vmBackupDetails is the run detail reported by the agent.
type vmBackupDetails struct {
	Guests []vmGuestSummary `json:"guests"`
}

// vmGuestSummary is a guest of a VM backup run (runinfo.GuestSummary).
type vmGuestSummary struct {
	VMID        int      `json:"vmid"`
	Type        string   `json:"type"`
	Name        string   `json:"name"`
	Consistency string   `json:"consistency"`
	Platform    string   `json:"platform"`
	Disks       int      `json:"disks"`
	Size        uint64   `json:"size"`
	Stored      uint64   `json:"stored"` // data on the disks
	New         *uint64  `json:"new"`    // added to the repository (agents 0.88 and newer)
	Changed     int      `json:"changed"`
	HotAdd      int      `json:"hot_add"`
	Excluded    []string `json:"excluded"`
	// Independent: VMware disks in independent mode, not backed up.
	Independent []string `json:"independent"`
	// Files volumes are stored as files below Path in the snapshot's tree
	// (LXC containers on ZFS); they are browsed like a file backup.
	Files int    `json:"files"`
	Path  string `json:"path"`
	// RunID is the run that holds this guest when the job page lists the
	// parts of a split VMware backup together (0 = the run shown).
	RunID int64 `json:"-"`
}

// Container reports whether the guest is a Proxmox LXC container.
func (g vmGuestSummary) Container() bool { return g.Type == "lxc" }

// VMs returns the virtual machines of the backup.
func (d *vmBackupDetails) VMs() []vmGuestSummary {
	var out []vmGuestSummary
	for _, g := range d.Guests {
		if !g.Container() {
			out = append(out, g)
		}
	}
	return out
}

// Containers returns the Proxmox LXC containers of the backup.
func (d *vmBackupDetails) Containers() []vmGuestSummary {
	var out []vmGuestSummary
	for _, g := range d.Guests {
		if g.Container() {
			out = append(out, g)
		}
	}
	return out
}

// HasFiles reports whether a guest has volumes stored as files.
func (d *vmBackupDetails) HasFiles() bool {
	for _, g := range d.Guests {
		if g.Files > 0 {
			return true
		}
	}
	return false
}

// IndependentDisks lists the VMware disks in independent mode the backup
// left out, as "VM: [datastore] file", for the job page (0.73 review M3).
func (d *vmBackupDetails) IndependentDisks() []string {
	var out []string
	for _, g := range d.Guests {
		for _, f := range g.Independent {
			out = append(out, g.Name+": "+f)
		}
	}
	return out
}

func vmDetails(run Run) *vmBackupDetails {
	// Copies of VM backups list their guests too.
	if (run.Kind != api.KindVMBackup && run.Kind != api.KindCopy) || len(run.Details) == 0 {
		return nil
	}
	var d vmBackupDetails
	if json.Unmarshal(run.Details, &d) != nil || len(d.Guests) == 0 {
		return nil
	}
	return &d
}

func vmRestoreOptions(run Run) *api.VMRestore {
	if len(run.VMRestore) == 0 {
		return nil
	}
	var o api.VMRestore
	if json.Unmarshal(run.VMRestore, &o) != nil {
		return nil
	}
	return &o
}

// minKeepGuestVersion is the first agent that keeps a guest it replaces
// until all disks of the backup are written (C1); older agents ignore
// RemoveFirst and always delete the guest first, so a failed restore left
// no guest at all.
const minKeepGuestVersion = "0.59.0"

// errAgentRemovesFirst refuses a replace that an older agent would carry
// out the old way (an English catalog key).
var errAgentRemovesFirst = errors.New("The agent on this Proxmox VE node is older than 0.59 and always deletes the existing guest before the disks are written: update the agent, or tick “Delete it before the disks are written”.")

// errVMRestoreAgent refuses a VM restore on an agent that the forms never
// offer for it: one running from recovery media (removed agents are not
// found at all). A crafted POST must not queue a run there (0.75 review
// S7; an English catalog key).
var errVMRestoreAgent = errors.New("VMs are restored by an installed agent on the host; an agent running a recovery system cannot restore them")

// vmRestoreAgentOK refuses an agent the VM restore forms do not offer.
func vmRestoreAgentOK(a Agent) error {
	if a.Recovery || a.RemovedAt != nil {
		return errVMRestoreAgent
	}
	return nil
}

// QueueVMRestore creates a vm-restore run from a VM backup run.
func (s *Store) QueueVMRestore(ctx context.Context, backupRunID, agentID int64, o api.VMRestore) (int64, error) {
	// Not on an agent without root (user mode, #161).
	if err := s.refuseUserMode(ctx, agentID, api.KindVMRestore); err != nil {
		return 0, err
	}
	b, err := s.GetRun(ctx, backupRunID)
	if err != nil {
		return 0, err
	}
	if vmDetails(b) == nil || b.SnapshotID == "" {
		return 0, errors.New("run has no VM backup to restore")
	}
	if b.Expired {
		return 0, errExpiredBackup
	}
	d := vmDetails(b)
	found := false
	if d != nil {
		for _, g := range d.Guests {
			found = found || g.VMID == o.VMID
		}
	}
	if !found {
		return 0, fmt.Errorf("guest %d is not in this backup", o.VMID)
	}
	a, err := s.GetAgent(ctx, agentID)
	if err != nil {
		return 0, errors.New("unknown agent")
	}
	if err := vmRestoreAgentOK(a); err != nil {
		return 0, err
	}
	inv := a.PVE()
	if inv == nil {
		return 0, fmt.Errorf("%s is not a Proxmox VE node or Hyper-V host", a.Hostname)
	}
	if p := d.Platform(); p != a.Platform() {
		return 0, fmt.Errorf("this is a %s backup; restore it on a %s host", platformLabel(p), platformLabel(p))
	}
	if o.Overwrite && !o.RemoveFirst && a.Platform() == "proxmox" && agentOlder(a, minKeepGuestVersion) {
		return 0, errAgentRemovesFirst
	}
	if o.NewVMID != 0 && o.NewVMID != -1 && (o.NewVMID < 100 || o.NewVMID > 999999999) {
		return 0, errors.New("guest IDs are between 100 and 999999999")
	}
	if o.Storage != "" {
		ok := false
		for _, st := range inv.Storage {
			ok = ok || st == o.Storage
		}
		if !ok {
			return 0, fmt.Errorf("storage %q is not available on %s", o.Storage, a.Hostname)
		}
	}
	o.Name = strings.TrimSpace(o.Name)
	if a.Platform() == "hyperv" {
		if o.NewVMID != 0 && o.NewVMID != -1 {
			return 0, errors.New("Hyper-V VMs are restored as a new VM or in place of the original")
		}
		// [ and ] are wildcards for Get-VM -Name (A2).
		if len(o.Name) > 100 || strings.ContainsAny(o.Name, "\t\r\n\\/:*?\"<>|[]") {
			return 0, errors.New(`the VM name has at most 100 characters and none of \ / : * ? " < > | [ ]`)
		}
	} else if len(o.Name) > 63 || strings.ContainsAny(o.Name, " \t\r\n:,=") {
		return 0, errors.New("the name may not contain spaces or : , = and has at most 63 characters")
	}
	opts, _ := json.Marshal(o)
	var id int64
	err = s.db.QueryRow(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, repo_url, target_id, snapshot_id, vm_restore)
		VALUES($1,$2,'vm-restore','manual',$3,$4,$5,$6) RETURNING id`,
		agentID, b.JobID, b.RepoURL, b.TargetID, b.SnapshotID, opts).Scan(&id)
	return id, err
}

// Platform of the guests in a VM backup ("proxmox" for older backups).
func (d *vmBackupDetails) Platform() string {
	if d != nil && len(d.Guests) > 0 && d.Guests[0].Platform != "" {
		return d.Guests[0].Platform
	}
	return "proxmox"
}

func platformLabel(p string) string {
	switch p {
	case "hyperv":
		return "Hyper-V"
	case "vmware":
		return "VMware ESXi"
	}
	return "Proxmox VE"
}

// HVClusterInfo is a Hyper-V failover cluster seen through its nodes' agents.
type HVClusterInfo struct {
	Name   string
	Nodes  []Agent
	Guests []pve.Guest // clustered VMs, wherever they run now
}

// hvClusters lists the Hyper-V failover clusters of the agents, by name.
func hvClusters(agents []Agent) []HVClusterInfo {
	byName := map[string]*HVClusterInfo{}
	var names []string
	for _, a := range agents {
		c := a.HVCluster()
		if c == "" || a.Recovery || a.RemovedAt != nil {
			continue
		}
		key := strings.ToLower(c)
		ci := byName[key]
		if ci == nil {
			ci = &HVClusterInfo{Name: c, Guests: []pve.Guest{}}
			byName[key] = ci
			names = append(names, key)
		}
		ci.Nodes = append(ci.Nodes, a)
		for _, g := range a.PVE().Guests {
			if g.Clustered && !slices.ContainsFunc(ci.Guests, func(x pve.Guest) bool { return x.VMID == g.VMID }) {
				ci.Guests = append(ci.Guests, g)
			}
		}
	}
	slices.Sort(names)
	out := make([]HVClusterInfo, 0, len(names))
	for _, n := range names {
		ci := byName[n]
		slices.SortFunc(ci.Guests, func(a, b pve.Guest) int { return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)) })
		out = append(out, *ci)
	}
	return out
}

// vmFormSelection reads the guests of a VM job form: vm_mode "all" (every
// guest, also later ones), "except" (every guest but the ticked ones) or
// "selected" (only the ticked ones).
func vmFormSelection(r *http.Request) (paths, excludes []string) {
	switch r.FormValue("vm_mode") {
	case "all":
		return []string{"*"}, nil
	case "except":
		return []string{"*"}, r.Form["vms"]
	}
	return r.Form["vms"], nil
}

// containerFiles reports whether a VM backup (or a copy of one) holds LXC
// containers stored as files, whose files can be restored like those of a
// file backup.
func containerFiles(run Run) bool {
	d := vmDetails(run)
	return d != nil && d.HasFiles()
}
