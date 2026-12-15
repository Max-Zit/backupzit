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
	"github.com/max-zit/backupzit/internal/vmspec"
)

// minCrossRestoreVersion is the first agent that restores a VM backed up on
// another hypervisor (0.74).
const minCrossRestoreVersion = "0.74.0"

// crossTarget is a host the "Restore to another hypervisor" form offers.
type crossTarget struct {
	Value    string // "proxmox:<agent ID>", "hyperv:<agent ID>", "vmware:<connection ID>"
	Platform string
	Label    string
	// Old: the agent (for VMware the connection's proxy agent) is older than
	// minCrossRestoreVersion.
	Old     bool
	Storage []string // Proxmox storages for VM disks, Hyper-V folders, datastores
	// Free is the free space of the Proxmox storages the agent reported
	// (agents 0.77 and newer, #163).
	Free    map[string]uint64
	Nodes   []string // ESXi hosts of a vCenter
	Cluster bool     // a node of a Hyper-V failover cluster
}

// crossRestoreData is what the form needs: the backup's platform, its VMs
// (containers cannot move) and the hosts of the other platforms.
type crossRestoreData struct {
	Source  string
	VMs     []vmGuestSummary
	Targets []crossTarget
}

// PlatformTargets returns the targets of one platform, for the form's
// option groups.
func (d *crossRestoreData) PlatformTargets(p string) []crossTarget {
	var out []crossTarget
	for _, t := range d.Targets {
		if t.Platform == p {
			out = append(out, t)
		}
	}
	return out
}

// Platforms lists the target platforms that have hosts, in a fixed order.
func (d *crossRestoreData) Platforms() []string {
	var out []string
	for _, p := range []string{vmspec.Proxmox, vmspec.HyperV, vmspec.VMware} {
		if len(d.PlatformTargets(p)) > 0 {
			out = append(out, p)
		}
	}
	return out
}

// crossPlatformLabel names a platform in the cross restore form and on run
// pages.
func crossPlatformLabel(p string) string {
	switch p {
	case vmspec.Proxmox:
		return "Proxmox VE"
	case vmspec.HyperV:
		return "Hyper-V"
	case vmspec.VMware:
		return "VMware"
	}
	return p
}

// crossRestoreFormData builds the form's data for a VM backup (nil when the
// run is none).
func (s *Server) crossRestoreFormData(ctx context.Context, vm *vmBackupDetails, agents []Agent) *crossRestoreData {
	if vm == nil {
		return nil
	}
	d := &crossRestoreData{Source: vm.Platform(), VMs: vm.VMs()}
	if len(d.VMs) == 0 {
		return nil
	}
	for _, a := range agents {
		inv := a.PVE()
		if inv == nil || a.RemovedAt != nil || a.Recovery {
			continue
		}
		p := a.Platform()
		if p == d.Source || (p != vmspec.Proxmox && p != vmspec.HyperV) {
			continue
		}
		t := crossTarget{Value: fmt.Sprintf("%s:%d", p, a.ID), Platform: p, Label: inv.Node, Old: agentOlder(a, minCrossRestoreVersion)}
		if t.Label == "" {
			t.Label = a.Label()
		}
		if p == vmspec.Proxmox {
			if a.Resources != nil && len(a.Resources.Storages) > 0 {
				t.Free = map[string]uint64{}
				for _, st := range a.Resources.Storages {
					t.Free[st.Name] = st.Free
				}
			}
			if len(inv.StorageInfo) > 0 {
				for _, st := range inv.StorageInfo {
					if st.VMs {
						t.Storage = append(t.Storage, st.ID)
					}
				}
			} else {
				t.Storage = inv.Storage
			}
		} else {
			t.Storage = inv.Storage
			t.Cluster = a.HVCluster() != ""
		}
		d.Targets = append(d.Targets, t)
	}
	if d.Source != vmspec.VMware {
		hosts, err := s.store.ListVMwareHosts(ctx)
		if err == nil {
			for _, h := range hosts {
				if h.ProxyAgentID == nil {
					continue
				}
				t := crossTarget{Value: fmt.Sprintf("vmware:%d", h.ID), Platform: vmspec.VMware, Label: h.Name}
				for _, a := range agents {
					if a.ID == *h.ProxyAgentID {
						t.Old = agentOlder(a, minCrossRestoreVersion)
					}
				}
				t.Storage = h.RestoreStorage() // not the instant recovery datastores
				if inv := h.Inv(); inv != nil {
					if h.IsVCenter() {
						t.Nodes = inv.Hosts
					}
				}
				d.Targets = append(d.Targets, t)
			}
		}
	}
	return d
}

// Allowed controller and network adapter models per target platform ("" is
// automatic: the agent picks by OS family, VirtIO SCSI / PVSCSI and VirtIO /
// VMXNET3 for Linux, SATA / LSI Logic SAS and E1000E for the others).
var (
	crossControllers = map[string][]string{vmspec.Proxmox: {"", "sata", "scsi"}, vmspec.VMware: {"", "lsisas", "pvscsi"}, vmspec.HyperV: {""}}
	crossNICModels   = map[string][]string{vmspec.Proxmox: {"", "e1000e", "virtio"}, vmspec.VMware: {"", "e1000e", "vmxnet3"}, vmspec.HyperV: {""}}
)

// crossRestoreRequest is the form of a cross restore.
type crossRestoreRequest struct {
	Target   string // platform
	TargetID int64  // agent ID (Proxmox, Hyper-V) or VMware connection ID
	O        api.VMRestore
}

// parseCrossRestore reads and checks the form.
func parseCrossRestore(r *http.Request, l *language) (crossRestoreRequest, error) {
	var q crossRestoreRequest
	vmid, err := strconv.Atoi(r.FormValue("vmid"))
	if err != nil {
		return q, errors.New(l.T("Choose the VM to restore."))
	}
	p, id, _ := strings.Cut(r.FormValue("cross_target"), ":")
	q.TargetID, err = strconv.ParseInt(id, 10, 64)
	if err != nil || (p != vmspec.Proxmox && p != vmspec.HyperV && p != vmspec.VMware) {
		return q, errors.New(l.T("Choose the host to restore the VM on."))
	}
	q.Target = p
	q.O = api.VMRestore{VMID: vmid, Target: p, NewVMID: -1, Name: strings.TrimSpace(r.FormValue("name")),
		Storage: strings.TrimSpace(r.FormValue("storage")), Network: strings.TrimSpace(r.FormValue("network")),
		Controller: r.FormValue("controller"), NICModel: r.FormValue("nic_model"),
		KeepMACs: r.FormValue("keep_macs") == "on", Start: r.FormValue("start") == "on", OS: r.FormValue("os")}
	switch q.O.OS {
	case "", vmspec.OSWindows, vmspec.OSLinux, vmspec.OSOther:
	default:
		return q, errors.New("unknown operating system")
	}
	if p == vmspec.VMware {
		q.O.Node = strings.TrimSpace(r.FormValue("node"))
	}
	if !slices.Contains(crossControllers[p], q.O.Controller) {
		return q, errors.New(l.T("This disk controller is not available on %s.", crossPlatformLabel(p)))
	}
	if !slices.Contains(crossNICModels[p], q.O.NICModel) {
		return q, errors.New(l.T("This network adapter model is not available on %s.", crossPlatformLabel(p)))
	}
	// The name and network go to qm, PowerShell and vSphere: the rules of
	// each platform's own restore, and no characters that could break out.
	n, net := q.O.Name, q.O.Network
	switch p {
	case vmspec.Proxmox:
		// The agent's own rules (pve.RestoreSpec), so that the run is not
		// refused only on the host.
		if n != "" && !pve.ValidSpecName(n) {
			return q, errors.New(`the name has at most 63 characters: letters, digits, "-" and "." (a DNS name)`)
		}
		if net != "" && !pve.ValidBridge(net) {
			return q, errors.New(l.T("The bridge name is not valid (e.g. vmbr0)."))
		}
	case vmspec.HyperV:
		if len(n) > 100 || strings.ContainsAny(n, "\t\r\n\\/:*?\"<>|[]") || strings.HasPrefix(n, ".") {
			return q, errors.New(`the VM name has at most 100 characters, none of \ / : * ? " < > | [ ] and does not start with a dot`)
		}
		if len(net) > 100 || strings.ContainsAny(net, "\t\r\n\\/:*?\"<>|[]`$") {
			return q, errors.New(l.T("The virtual switch name is not valid."))
		}
	case vmspec.VMware:
		if len(n) > 80 || badVMName.MatchString(n) {
			return q, errors.New(`the VM name has at most 80 characters and none of / \ : * ? " < > | %`)
		}
		if len(net) > 80 || badVMName.MatchString(net) {
			return q, errors.New(l.T("The port group name is not valid."))
		}
	}
	return q, nil
}

// handleVMCrossRestore serves the "Restore to another hypervisor" form of
// a VM restore point. Permission and checks are those of the VM restore:
// the restore page's route requires the restore permission.
func (s *Server) handleVMCrossRestore(w http.ResponseWriter, r *http.Request, runID int64, back string) {
	l := requestLanguage(r)
	q, err := parseCrossRestore(r, l)
	if err != nil {
		redirectErr(w, r, back, err)
		return
	}
	rid, err := s.queueVMCrossRestore(r.Context(), l, runID, q)
	if err != nil {
		redirectErr(w, r, back, err)
		return
	}
	s.audit(r, "restore.vm-cross", "run #%d: guest %d from backup #%d to %s (target %d, storage %q, network %q, controller %q, nic %q, keep MACs %v, start %v, os %q)",
		rid, q.O.VMID, runID, q.Target, q.TargetID, q.O.Storage, q.O.Network, q.O.Controller, q.O.NICModel, q.O.KeepMACs, q.O.Start, q.O.OS)
	redirectMsg(w, r, fmt.Sprintf("/runs/%d", rid), "VM restore queued.")
}

// queueVMCrossRestore checks a cross restore against the backup and the
// target and creates its vm-restore run on the target's agent (for VMware
// the connection's proxy agent, with the connection like a VMware restore).
func (s *Server) queueVMCrossRestore(ctx context.Context, l *language, backupRunID int64, q crossRestoreRequest) (int64, error) {
	b, err := s.store.GetRun(ctx, backupRunID)
	if err != nil {
		return 0, err
	}
	d := vmDetails(b)
	if d == nil || b.SnapshotID == "" {
		return 0, errors.New("run has no VM backup to restore")
	}
	if b.Expired {
		return 0, errors.New("this backup was removed by the retention policy")
	}
	var g *vmGuestSummary
	for i := range d.Guests {
		if d.Guests[i].VMID == q.O.VMID {
			g = &d.Guests[i]
		}
	}
	if g == nil {
		return 0, fmt.Errorf("guest %d is not in this backup", q.O.VMID)
	}
	src := g.Platform
	if src == "" {
		src = d.Platform()
	}
	if g.Container() {
		return 0, errors.New(l.T("Proxmox VE containers can only be restored to Proxmox VE."))
	}
	if src == q.Target {
		return 0, errors.New(l.T("This VM was backed up on %s: restore it with the VM restore above.", crossPlatformLabel(src)))
	}
	var (
		agentID int64
		hostID  *int64
		storage []string
	)
	if q.Target == vmspec.VMware {
		h, err := s.store.GetVMwareHost(ctx, q.TargetID)
		if err != nil {
			return 0, errors.New("unknown VMware host")
		}
		if h.ProxyAgentID == nil {
			return 0, fmt.Errorf("choose a proxy agent for %s first", h.Name)
		}
		if err := checkVMwareNode(h, q.O.Node); err != nil {
			return 0, err
		}
		a, err := s.store.GetAgent(ctx, *h.ProxyAgentID)
		if err != nil {
			return 0, errors.New("unknown agent")
		}
		if err := vmRestoreAgentOK(a); err != nil {
			return 0, errors.New(l.T(err.Error()))
		}
		// Not on an agent without root (user mode, #161).
		if err := userModeRunErr(a, api.KindVMRestore); err != nil {
			return 0, err
		}
		if agentOlder(a, minCrossRestoreVersion) {
			return 0, errors.New(l.T("The agent on %s (%s) cannot restore VMs from another hypervisor yet; update it to %s or newer (Agents page).", a.Hostname, a.Version, minCrossRestoreVersion))
		}
		storage = h.RestoreStorage()
		agentID, hostID = a.ID, &h.ID
	} else {
		a, err := s.store.GetAgent(ctx, q.TargetID)
		if err != nil {
			return 0, errors.New("unknown agent")
		}
		// Like the form (crossRestoreFormData), also on a crafted POST.
		if err := vmRestoreAgentOK(a); err != nil {
			return 0, errors.New(l.T(err.Error()))
		}
		// Not on an agent without root (user mode, #161).
		if err := userModeRunErr(a, api.KindVMRestore); err != nil {
			return 0, err
		}
		inv := a.PVE()
		if inv == nil || a.Platform() != q.Target {
			return 0, errors.New(l.T("%s is not a %s host.", a.Hostname, crossPlatformLabel(q.Target)))
		}
		if agentOlder(a, minCrossRestoreVersion) {
			return 0, errors.New(l.T("The agent on %s (%s) cannot restore VMs from another hypervisor yet; update it to %s or newer (Agents page).", a.Hostname, a.Version, minCrossRestoreVersion))
		}
		storage = inv.Storage
		agentID = a.ID
		if q.Target == vmspec.HyperV {
			// A new VM on a node of a failover cluster becomes a cluster
			// role, as with the VM restore.
			q.O.HVCluster = a.HVCluster() != ""
		}
	}
	if q.O.Storage != "" && !slices.Contains(storage, q.O.Storage) {
		return 0, errors.New(l.T("%s is not available on the chosen host.", q.O.Storage))
	}
	opts, _ := json.Marshal(q.O)
	var id int64
	err = s.store.db.QueryRow(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, repo_url, target_id, snapshot_id, vm_restore, vmware_host_id)
		VALUES($1,$2,'vm-restore','manual',$3,$4,$5,$6,$7) RETURNING id`,
		agentID, b.JobID, b.RepoURL, b.TargetID, b.SnapshotID, opts, hostID).Scan(&id)
	return id, err
}

// CrossTarget names the platform a vm-restore run restores to when it is a
// restore from another hypervisor ("" otherwise), for run lists.
func (r Run) CrossTarget() string {
	if r.Kind != api.KindVMRestore || len(r.VMRestore) == 0 {
		return ""
	}
	var o struct {
		Target string `json:"target"`
	}
	if json.Unmarshal(r.VMRestore, &o) != nil {
		return ""
	}
	if o.Target == "" {
		return ""
	}
	return crossPlatformLabel(o.Target)
}

// crossSource names the platform the backup of a cross restore run was made
// on ("" when unknown or not a cross restore), for the run page.
func (s *Store) crossSource(ctx context.Context, run Run) string {
	o := vmRestoreOptions(run)
	if run.Kind != api.KindVMRestore || o == nil || o.Target == "" || run.SnapshotID == "" {
		return ""
	}
	var details []byte
	if err := s.db.QueryRow(ctx, `SELECT details FROM runs WHERE snapshot_id=$1 AND kind IN ('vm-backup','copy') AND details IS NOT NULL ORDER BY id LIMIT 1`,
		run.SnapshotID).Scan(&details); err != nil {
		return ""
	}
	var d vmBackupDetails
	if json.Unmarshal(details, &d) != nil {
		return ""
	}
	for _, g := range d.Guests {
		if g.VMID == o.VMID && g.Platform != "" {
			return crossPlatformLabel(g.Platform)
		}
	}
	if len(d.Guests) == 0 {
		return ""
	}
	return crossPlatformLabel(d.Platform())
}
