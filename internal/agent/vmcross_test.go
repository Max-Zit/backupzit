package agent

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/hyperv"
	"github.com/max-zit/backupzit/internal/pve"
	"github.com/max-zit/backupzit/internal/vmspec"
)

// The OS family chosen in the console replaces the one read from the
// backup; the source's type string stays only with the same family.
func TestApplyOS(t *testing.T) {
	for _, c := range []struct {
		os, wantOS, wantHint string
	}{
		{"", vmspec.OSOther, "solaris"},
		{vmspec.OSOther, vmspec.OSOther, "solaris"},
		{vmspec.OSWindows, vmspec.OSWindows, ""},
		{vmspec.OSLinux, vmspec.OSLinux, ""},
	} {
		s := vmspec.Spec{OS: vmspec.OSOther, OSHint: "solaris"}
		if err := applyOS(&s, c.os); err != nil || s.OS != c.wantOS || s.OSHint != c.wantHint {
			t.Errorf("%q: %q %q %v", c.os, s.OS, s.OSHint, err)
		}
	}
	if err := applyOS(&vmspec.Spec{}, "beos"); err == nil {
		t.Error("unknown family accepted")
	}
}

// A restore to VMware runs on the proxy agent, which is neither a Proxmox
// VE node nor a Hyper-V host: the run's VMware connection lets it past the
// host check (it then fails later here, on the missing repository).
func TestVMRestoreVMwareTargetOnProxy(t *testing.T) {
	if pve.Available() || hyperv.Available() {
		t.Skip("this machine is a hypervisor host")
	}
	a := &Agent{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	const notHost = "neither a Proxmox VE node nor a Hyper-V host"
	cross := &api.VMRestore{VMID: 1, Target: vmspec.VMware, NewVMID: -1}
	if res := a.vmRestore(context.Background(), api.Run{VMRestore: cross, VMware: &api.VMwareHost{Name: "esx1"}}); strings.Contains(res.Message, notHost) {
		t.Errorf("restore to VMware refused on the proxy: %s", res.Message)
	}
	// Without the connection the agent has nothing to restore onto.
	if res := a.vmRestore(context.Background(), api.Run{VMRestore: cross}); !strings.Contains(res.Message, notHost) {
		t.Errorf("restore without a VMware connection: %s", res.Message)
	}
	// A backup run is not let through by restore options.
	if res := a.vmBackup(context.Background(), api.Run{VMRestore: cross}); !strings.Contains(res.Message, notHost) {
		t.Errorf("backup with restore options: %s", res.Message)
	}
}

// The run message names the TPM once: the conversion's note is left out
// when the target reports what became of the TPM in its own note.
func TestCrossNotesTPMOnce(t *testing.T) {
	spec := []string{"dynamic memory becomes fixed", vmspec.NoteTPM}
	for _, tc := range []struct {
		name   string
		target []string
	}{
		{"proxmox", []string{"the VM has a new, empty TPM: the source's TPM state is not carried over (BitLocker and other keys sealed to it need their recovery key)", "Linux may name the new network adapters differently"}},
		{"vmware no key provider", []string{"the source VM had a virtual TPM; this host has no key provider (vCenter), so the VM has none: BitLocker or other keys sealed to the old TPM need their recovery key"}},
		{"vmware new vtpm", []string{"the VM has a new, empty virtual TPM: BitLocker or other keys sealed to the old TPM need their recovery key"}},
		{"hyper-v gen1", []string{"a generation 1 (BIOS) VM cannot have a virtual TPM: the restored VM has none"}},
		{"target silent", []string{"Linux may name the new network adapters differently"}},
		{"no target notes", nil},
	} {
		all := crossNotes(spec, tc.target)
		tpm, targetTPM := 0, false
		for _, n := range all {
			if strings.Contains(n, "TPM") {
				tpm++
			}
		}
		for _, n := range tc.target {
			targetTPM = targetTPM || strings.Contains(n, "TPM")
		}
		want := 1 + len(tc.target) // the memory note and the target's
		if !targetTPM {
			want++ // the conversion's TPM note stays
		}
		if tpm != 1 || all[0] != "dynamic memory becomes fixed" || len(all) != want {
			t.Errorf("%s: %d TPM notes in %q", tc.name, tpm, all)
		}
	}
	// No TPM: nothing is dropped.
	if got := crossNotes([]string{"a"}, []string{"b"}); strings.Join(got, ",") != "a,b" {
		t.Errorf("notes %q", got)
	}
}
