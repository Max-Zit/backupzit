package agent

import (
	"testing"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/vmware"
)

// Finishing or discarding an instant VM the agent serves no more goes by what
// the host lists.
func TestInstantWithoutRecord(t *testing.T) {
	for _, c := range []struct{ name, moid, vmx, want string }{
		{"gone", "", "", api.StatusSuccess},
		{"moved", "12", "[datastore1] web/web.vmx", api.StatusWarning},
		{"moved in vCenter", "vm-12", "[san] web/web.vmx", api.StatusWarning},
		{"served by another agent", "12", "[backupzit-proxy2] web/web.vmx", api.StatusFailed},
	} {
		vms := []vmware.VM{{MoID: "1", Name: "other", VMX: "[backupzit-proxy2] o/o.vmx"}}
		if c.moid != "" {
			vms = append(vms, vmware.VM{MoID: c.moid, Name: "web", VMX: c.vmx})
		}
		if res := instantWithoutRecord(vms, 12); res.Status != c.want {
			t.Errorf("%s: %s %q, want %s", c.name, res.Status, res.Message, c.want)
		}
	}
}
