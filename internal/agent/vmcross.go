package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/hyperv"
	"github.com/max-zit/backupzit/internal/pve"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/vmspec"
	"github.com/max-zit/backupzit/internal/vmware"
)

// crossRestore restores a VM backed up on one hypervisor onto another
// (0.74): the guest's stored configuration becomes a vmspec.Spec, and the
// target platform creates a new VM from it and writes the disk images. It
// never overwrites a VM: the result is always a new one.
func (a *Agent) crossRestore(ctx context.Context, run api.Run, r *repo.Repository, sn *repo.Snapshot) api.RunResult {
	o := run.VMRestore
	var g *repo.Guest
	for i := range sn.Guests {
		if sn.Guests[i].VMID == o.VMID {
			g = &sn.Guests[i]
		}
	}
	if g == nil {
		return failed(fmt.Errorf("guest %d is not in this backup", o.VMID))
	}
	if g.Platform == o.Target {
		return failed(fmt.Errorf("the backup was made on %s: use the normal VM restore", o.Target))
	}
	s, err := vmspec.FromGuest(*g)
	if err != nil {
		return failed(err)
	}
	if err := applyOS(&s, o.OS); err != nil {
		return failed(err)
	}
	logf := func(msg string, kv ...any) { a.log.Info(msg, append([]any{"run", run.ID}, kv...)...) }
	progress := func(done, total uint64) { a.progress(ctx, done, total, 0) }
	var (
		res     any
		name    string
		where   string
		started bool
		bytes   uint64
		notes   []string
	)
	switch o.Target {
	case vmspec.Proxmox:
		if !pve.Available() {
			return failed(fmt.Errorf("this machine is not a Proxmox VE node"))
		}
		pr, err := pve.RestoreSpec(ctx, r, sn, s, pve.SpecOptions{NewVMID: o.NewVMID, Name: o.Name, Storage: o.Storage, Network: o.Network,
			Controller: o.Controller, NICModel: o.NICModel, KeepMACs: o.KeepMACs, Start: o.Start, Log: logf, Progress: progress})
		if err != nil {
			return failed(err)
		}
		res, name, where, started, bytes, notes = pr, fmt.Sprintf("%d (%s)", pr.VMID, pr.Name), "node "+pr.Node, pr.Started, pr.Bytes, pr.Notes
	case vmspec.HyperV:
		if !hyperv.Available() {
			return failed(fmt.Errorf("this machine is not a Hyper-V host"))
		}
		hr, err := hyperv.RestoreSpec(ctx, r, sn, s, hyperv.SpecOptions{Name: o.Name, Folder: o.Storage, Network: o.Network, KeepMACs: o.KeepMACs,
			Start: o.Start, Cluster: o.HVCluster, Log: logf, Progress: progress})
		if err != nil {
			return failed(err)
		}
		res, name, where, started, bytes, notes = hr, fmt.Sprintf("%q", hr.Name), hr.Host, hr.Started, hr.Bytes, hr.Notes
	case vmspec.VMware:
		if run.VMware == nil {
			return failed(fmt.Errorf("the VMware connection is missing"))
		}
		c, err := vmwareConnect(ctx, run.VMware)
		if err != nil {
			return failed(err)
		}
		defer c.Logout()
		vr, err := c.RestoreSpec(ctx, r, sn, s, vmware.SpecOptions{Name: o.Name, Datastore: o.Storage, Node: o.Node, Network: o.Network,
			Controller: o.Controller, NICModel: o.NICModel, KeepMACs: o.KeepMACs, Start: o.Start,
			Progress: func(done, total uint64) { bytes = done; progress(done, total) }, Log: logf})
		if err != nil {
			return failed(err)
		}
		res, name, where, started, notes = vr, fmt.Sprintf("%q", vr.Name), run.VMware.Name, vr.Started, vr.Notes
	default:
		return failed(fmt.Errorf("unknown target hypervisor %q", o.Target))
	}
	msg := fmt.Sprintf("VM %s restored from a %s backup on %s", name, platformName(g.Platform), where)
	if started {
		msg += " and started"
	}
	if all := crossNotes(s.Notes, notes); len(all) > 0 {
		msg += ". " + strings.Join(all, "; ")
	}
	details, _ := json.Marshal(res)
	stats, _ := json.Marshal(map[string]uint64{"bytes": bytes})
	return api.RunResult{Status: api.StatusSuccess, Message: msg, Details: details, Stats: stats}
}

// crossNotes joins the conversion's notes and the target's: the
// conversion's TPM note is left out when the target reports what became of
// the TPM itself, so the message names it once.
func crossNotes(spec, target []string) []string {
	tpm := slices.ContainsFunc(target, func(n string) bool { return strings.Contains(n, "TPM") })
	all := make([]string, 0, len(spec)+len(target))
	for _, n := range spec {
		if !(tpm && n == vmspec.NoteTPM) {
			all = append(all, n)
		}
	}
	return append(all, target...)
}

// applyOS sets the OS family chosen in the console over the one read from
// the backup (Hyper-V records none). The source's own type string only
// stays when the family is unchanged.
func applyOS(s *vmspec.Spec, os string) error {
	switch os {
	case "":
		return nil
	case vmspec.OSWindows, vmspec.OSLinux, vmspec.OSOther:
	default:
		return fmt.Errorf("unknown operating system family %q", os)
	}
	if s.OS != os {
		s.OS, s.OSHint = os, ""
	}
	return nil
}

// platformName is the name of a hypervisor platform for messages.
func platformName(p string) string {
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
