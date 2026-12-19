package server

import (
	"encoding/json"
	"testing"

	"github.com/max-zit/backupzit/internal/pve"
)

// 0.71 X1: the groups go by the OS family pinned at the first poll; a poll
// that changes to another family is noted once.
func TestOSFamilyPin(t *testing.T) {
	a := Agent{ID: 1, OS: "Windows Server 2022", OSFamily: GroupLinux}
	if (JobGroup{Scope: GroupWindows}).Matches(a) || !(JobGroup{Scope: GroupLinux}).Matches(a) || a.IsWindows() || !a.OtherOS() {
		t.Fatal("a pinned Linux agent claiming Windows")
	}
	if (JobGroup{Kind: JobImage, Scope: GroupAgents, AgentIDs: []int64{1}}).Matches(a) {
		t.Fatal("disk image member for a pinned Linux agent")
	}
	if b := (Agent{ID: 2, OS: "Ubuntu 24.04.1 LTS"}); agentPlatform(b) != GroupLinux || b.OtherOS() {
		t.Fatal("an agent before its first poll goes by its system")
	}
	for _, c := range []struct {
		ch   agentChange
		want bool
	}{
		{agentChange{OldOS: "Ubuntu", OS: "Windows 11", OSFamily: GroupLinux}, true},
		{agentChange{OldOS: "Windows 11", OS: "Windows Server 2022", OSFamily: GroupLinux}, false}, // noted already
		{agentChange{OldOS: "Windows 11", OS: "Ubuntu", OSFamily: GroupLinux}, false},              // back to its own
		{agentChange{OldOS: "Ubuntu 22.04", OS: "Ubuntu 24.04", OSFamily: GroupLinux}, false},
		{agentChange{OldOS: "Windows 11", OS: "Windows 11", OSFamily: GroupWindows}, false},
		{agentChange{OldOS: "", OS: "darwin", OSFamily: GroupMacOS}, false}, // the first poll pins it
		{agentChange{OldOS: "darwin", OS: "", OSFamily: GroupMacOS}, false},
	} {
		if got := c.ch.reportsOtherOS(); got != c.want {
			t.Errorf("%+v: %v", c.ch, got)
		}
	}
}

// A Hyper-V cluster job takes only trusted nodes; a node joins when a
// trusted node of its cluster lists it, never under the name of a node that
// has its trusted agent already.
func TestClusterVouch(t *testing.T) {
	node := func(id int64, name, cluster, ok string, nodes ...string) Agent {
		b, _ := json.Marshal(pve.Inventory{Platform: "hyperv", Node: name, ClusterName: cluster, ClusterNodes: nodes})
		return Agent{ID: id, Hostname: name, EnrollHostname: name, OS: "Windows Server 2022", Hypervisor: b, HVClusterOK: ok}
	}
	g := JobGroup{Kind: JobVM, Scope: GroupHVCluster, Options: JobOptions{HVCluster: "HVC"}}
	hv1 := node(1, "HV1", "HVC", "hvc", "HV1", "hv2.corp.example", "HV3")
	hv2 := node(2, "HV2", "HVC", "")
	evil := node(3, "EVIL", "HVC", "")
	twin := node(4, "hv1", "HVC", "")
	other := node(5, "HV3", "OTHER", "") // listed, but reports another cluster
	moved := node(6, "HV4", "HVC", "OLD")
	agents := []Agent{hv1, hv2, evil, twin, other, moved}
	if !g.Matches(hv1) || g.Matches(hv2) || g.Matches(evil) || g.Matches(moved) {
		t.Fatal("cluster job matches untrusted nodes")
	}
	if by := clusterVouch(hv2, agents); by == nil || by.ID != hv1.ID {
		t.Fatalf("listed node not vouched for: %v", by)
	}
	for _, a := range []Agent{hv1, evil, twin, other, moved} {
		if by := clusterVouch(a, agents); by != nil {
			t.Errorf("%s (agent %d) vouched for by %s", a.Hostname, a.ID, by.Hostname)
		}
	}
	if !moved.HVClusterWaits() || hv1.HVClusterWaits() || other.HVCluster() != "OTHER" {
		t.Fatal("waiting state")
	}
	// 0.78 F1: the node name is the agent's own claim. An agent that enrolled
	// under another host name, or a name two agents claim, waits for a user.
	laptop := hv2
	laptop.EnrollHostname = "laptop7"
	if by := clusterVouch(laptop, []Agent{hv1, laptop}); by != nil {
		t.Fatal("vouched for an agent that enrolled under another host name")
	}
	fake := node(7, "HV2", "HVC", "")
	fake.EnrollHostname = "hv2.corp.example"
	for _, a := range []Agent{hv2, fake} {
		if by := clusterVouch(a, []Agent{hv1, hv2, fake}); by != nil {
			t.Errorf("agent %d vouched for while two agents claim the node", a.ID)
		}
	}
	if by := clusterVouch(fake, []Agent{hv1, fake}); by == nil {
		t.Fatal("the full enrollment name of a listed node is not accepted")
	}
	// Without a trusted node nobody gets in by itself.
	hv1.HVClusterOK = ""
	if by := clusterVouch(hv2, []Agent{hv1, hv2}); by != nil {
		t.Fatal("vouched for by an untrusted node")
	}
}
