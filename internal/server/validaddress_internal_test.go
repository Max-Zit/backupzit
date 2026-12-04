package server

import "testing"

// Security review D6: a host that starts with "-" would read as an option
// to mount or other tools on the agent.
func TestValidAddress(t *testing.T) {
	for a, want := range map[string]bool{
		"nas.lan": true, "192.168.1.10": true, "nas.lan:445": true, "[fe80::1]:22": true, "fe80::1": true,
		"": false, "-o": false, "-oProxyCommand=x": false, "-x:445": false, "a b": false, "u@h": false, "h/x": false,
	} {
		if got := validAddress(a); got != want {
			t.Errorf("validAddress(%q) = %v, want %v", a, got, want)
		}
	}
}
