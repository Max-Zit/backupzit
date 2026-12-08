package agent

import (
	"errors"
	"net"
	"testing"
	"time"
)

// The NFS allow-list follows the running instant recoveries: it is built
// again every 30 seconds, so the host of a finished recovery loses access
// and a host added later (or resolvable later) gains it.
func TestInstantAllowListIsRebuilt(t *testing.T) {
	clock := time.Unix(1_000_000, 0)
	hosts := []string{"esx1"}
	dns := map[string]string{"esx1": "192.0.2.1", "esx2": "192.0.2.2"}
	lookups, logs := 0, 0
	allowed := instantAllowList(func() []string { return hosts },
		func(h string) ([]net.IP, error) {
			lookups++
			if a, ok := dns[h]; ok {
				return []net.IP{net.ParseIP(a)}, nil
			}
			return nil, errors.New("no such host")
		},
		func() time.Time { return clock },
		func(string, ...any) { logs++ })
	esx1, esx2 := net.ParseIP("192.0.2.1"), net.ParseIP("192.0.2.2")

	if !allowed(esx1) || allowed(esx2) {
		t.Fatal("first list: want esx1 only")
	}
	// Within 30 seconds the list is not built again.
	hosts = []string{"esx2"}
	clock = clock.Add(10 * time.Second)
	if !allowed(esx1) || lookups != 1 {
		t.Fatalf("rebuilt too early (%d lookups)", lookups)
	}
	// After 30 seconds: esx1's recovery is gone, esx2's started.
	clock = clock.Add(25 * time.Second)
	if allowed(esx1) {
		t.Error("host of a finished recovery still allowed")
	}
	if !allowed(esx2) {
		t.Error("host of a new recovery not allowed")
	}
	// A host that cannot be resolved is logged once and tried again.
	hosts = []string{"esx3"}
	for i := 0; i < 3; i++ {
		clock = clock.Add(31 * time.Second)
		allowed(esx2)
	}
	if logs != 1 {
		t.Errorf("unresolvable host logged %d times, want once", logs)
	}
	dns["esx3"] = "192.0.2.3"
	clock = clock.Add(31 * time.Second)
	if !allowed(net.ParseIP("192.0.2.3")) {
		t.Error("host resolvable later is not allowed")
	}
}
