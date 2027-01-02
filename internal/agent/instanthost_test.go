package agent

import (
	"testing"

	"github.com/max-zit/backupzit/internal/vmware"
)

// Without a chosen ESXi host an instant VM starts on the host of the original
// VM, as the form says, not on the first host of the vCenter.
func TestInstantHost(t *testing.T) {
	a := []string{"10.0.0.1"}
	hosts := []vmware.Host{{Name: "off", Addresses: a}, {Name: "esx1", Connected: true, Addresses: a}, {Name: "esx2", Connected: true, Addresses: a}, {Name: "bare", Connected: true}, {Name: "service", Connected: true, Maintenance: true, Addresses: a}}
	for _, c := range []struct{ chosen, original, want string }{
		{"", "ESX2", "esx2"},
		{"", "", "esx1"},
		{"", "off", "esx1"},
		{"", "gone", "esx1"},
		{"", "service", "esx1"},
		{"esx1", "esx2", "esx1"},
		{"off", "esx2", ""},
		{"bare", "esx2", ""},
	} {
		got := ""
		if h := instantHost(hosts, c.chosen, c.original); h != nil {
			got = h.Name
		}
		if got != c.want {
			t.Errorf("chosen %q, original %q: %q, want %q", c.chosen, c.original, got, c.want)
		}
	}
}
