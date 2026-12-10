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
