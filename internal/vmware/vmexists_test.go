package vmware

import (
	"context"
	"crypto/tls"
	"testing"

	"github.com/vmware/govmomi/simulator"
)

// Whether the original VM still exists is known, or it counts as existing: an
// instant copy never starts with its MAC address and UUID by mistake.
func TestVMExistsWhenTheListFails(t *testing.T) {
	model := simulator.ESX()
	defer model.Remove()
	if err := model.Create(); err != nil {
		t.Fatal(err)
	}
	model.Service.TLS = new(tls.Config)
	s := model.Service.NewServer()
	defer s.Close()
	pw, _ := s.URL.User.Password()
	c, err := Connect(t.Context(), Conn{Host: s.URL.Host, User: s.URL.User.Username(), Password: pw})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Logout()
	vms, err := c.VMs(t.Context())
	if err != nil || len(vms) == 0 {
		t.Fatalf("VMs: %v %v", vms, err)
	}
	if ok, err := c.VMExists(t.Context(), vms[0].UUID); !ok || err != nil {
		t.Errorf("a VM of the host: %v %v", ok, err)
	}
	if ok, err := c.VMExists(t.Context(), "00000000-0000-0000-0000-000000000000"); ok || err != nil {
		t.Errorf("no such VM: %v %v", ok, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if ok, err := c.VMExists(ctx, vms[0].UUID); !ok || err == nil {
		t.Errorf("the list failed: %v %v", ok, err)
	}
}
