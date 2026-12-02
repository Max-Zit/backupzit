package server

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// #112: dist/ keeps the agent packages of the last versions; files without
// an agent version in their name, this console's version and versions an
// agent update installs now stay.
func TestPlanDist(t *testing.T) {
	dir := t.TempDir()
	files := []string{
		"backupzit-agent-0.63.0-x64.msi", "backupzit-agent-0.63.0-x64-legacy.msi", "backupzit-agent_0.63.0_amd64.deb", "agent-manifest-0.63.0.json", "agent-manifest-0.63.0.json.sig",
		"backupzit-agent-0.64.0-x64.msi", "backupzit-agent-0.64.0.x86_64.rpm", "backupzit-agent_0.64.0_darwin_universal.pkg", "agent-manifest-0.64.0.json",
		"backupzit-agent-0.65.0-x64.msi", "agent-manifest-0.65.0.json",
		"backupzit-agent-0.66.0-x64.msi", "agent-manifest-0.66.0.json", "agent-manifest-0.66.0.json.sig",
		"backupzit-recovery-winpe.iso", "backupzit-agent-custom.msi", "notes.txt",
	}
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(dir, f), make([]byte, 10), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	os.Mkdir(filepath.Join(dir, "sub"), 0o700)
	u, rm := planDist(dir, 2, map[string]bool{"0.63.0": true})
	if !slices.Equal(u.Versions, []string{"0.66.0", "0.65.0", "0.64.0", "0.63.0"}) || !slices.Equal(u.Remove, []string{"0.64.0"}) {
		t.Fatalf("versions %v, remove %v", u.Versions, u.Remove)
	}
	slices.Sort(rm)
	if want := []string{"agent-manifest-0.64.0.json", "backupzit-agent-0.64.0-x64.msi", "backupzit-agent-0.64.0.x86_64.rpm", "backupzit-agent_0.64.0_darwin_universal.pkg"}; !slices.Equal(rm, want) {
		t.Fatalf("remove files %v", rm)
	}
	if u.Total != uint64(10*len(files)) || u.Old != 40 || u.OldFiles != 4 {
		t.Fatalf("sizes %+v", u)
	}
	if _, rm := planDist(dir, 0, nil); len(rm) != 0 {
		t.Fatalf("keep 0 removes %v", rm)
	}
	if u, _ := planDist(dir, 1, nil); !slices.Equal(u.Remove, []string{"0.65.0", "0.64.0", "0.63.0"}) {
		t.Fatalf("keep 1: %v", u.Remove)
	}
	for _, n := range []string{"backupzit-recovery-winpe.iso", "backupzit-agent-custom.msi", "notes.txt", "agent-manifest-x.json"} {
		if _, ok := distVersion(n); ok {
			t.Errorf("%s counted as a version", n)
		}
	}
	keep := UpdateSettings{}
	if keep.AgentVersionsKept() != 2 || keep.PreUpgradeKept() != 3 {
		t.Fatalf("defaults %d %d", keep.AgentVersionsKept(), keep.PreUpgradeKept())
	}
	zero := 0
	if (UpdateSettings{KeepAgentVersions: &zero}).AgentVersionsKept() != 0 {
		t.Fatal("0 is not kept as all")
	}
}
