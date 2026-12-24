package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
)

// #161: what an agent in user mode (Linux, without root) may get.
func TestUserModeJobsAndRuns(t *testing.T) {
	user := Agent{Hostname: "seedbox", OS: "Ubuntu 24.04.1 LTS", UserMode: true}
	root := Agent{Hostname: "server", OS: "Ubuntu 24.04.1 LTS"}
	for _, k := range []string{JobFiles, JobM365, JobGWS, JobCopy} {
		if err := userModeJobErr(user, k); err != nil {
			t.Errorf("%s refused: %v", k, err)
		}
	}
	for _, k := range []string{JobImage, JobSystem, JobVM, JobSQL, JobNAS} {
		if err := userModeJobErr(user, k); err == nil || !strings.Contains(err.Error(), "user mode") {
			t.Errorf("%s not refused: %v", k, err)
		}
		if err := userModeJobErr(root, k); err != nil {
			t.Errorf("%s refused for root: %v", k, err)
		}
	}
	for _, k := range []string{api.KindSystemRestore, api.KindImageRestore, api.KindVMRestore, api.KindVMInstant, api.KindSQLRestore, api.KindAgentUpdate, api.KindAgentUninstall, api.KindVMwareProbe, api.KindLeftoverCleanup} {
		if err := userModeRunErr(user, k); err == nil {
			t.Errorf("run %s not refused", k)
		}
		if err := userModeRunErr(root, k); err != nil {
			t.Errorf("run %s refused for root: %v", k, err)
		}
	}
	if err := userModeRunErr(user, api.KindAgentUpdate); err == nil || !strings.Contains(err.Error(), "by hand") {
		t.Errorf("update: %v", err)
	}
	for _, k := range []string{api.KindBackup, api.KindRestore, api.KindCopy, api.KindVerify, api.KindRepoCheck, api.KindTargetTest, api.KindAgentLog} {
		if err := userModeRunErr(user, k); err != nil {
			t.Errorf("run %s refused: %v", k, err)
		}
	}
	// A restore of a NAS shares backup to its place mounts the share.
	run := &Run{Kind: api.KindRestore}
	if err := userModeDispatchErr(user, run, &api.Run{Kind: api.KindRestore, NAS: &api.NASShare{URL: "smb://nas/data"}}); err == nil {
		t.Error("NAS restore not refused")
	}
	if err := userModeDispatchErr(user, run, &api.Run{Kind: api.KindRestore, RestoreTarget: "/home/u/restore"}); err != nil {
		t.Errorf("restore into a folder refused: %v", err)
	}
	if err := userModeDispatchErr(root, run, &api.Run{Kind: api.KindRestore, NAS: &api.NASShare{URL: "smb://nas/data"}}); err != nil {
		t.Errorf("NAS restore refused for root: %v", err)
	}
}

// Groups of kinds an agent without root cannot run leave it out.
func TestUserModeGroupMatch(t *testing.T) {
	user := Agent{ID: 1, OS: "Ubuntu 24.04.1 LTS", OSFamily: GroupLinux, UserMode: true}
	for _, c := range []struct {
		g    JobGroup
		want bool
	}{
		{JobGroup{Kind: JobFiles, Scope: GroupLinux}, true},
		{JobGroup{Kind: JobFiles, Scope: GroupAll}, true},
		{JobGroup{Kind: JobSystem, Scope: GroupLinux}, false},
		{JobGroup{Kind: JobSystem, Scope: GroupAgents, AgentIDs: []int64{1}}, false},
		{JobGroup{Kind: JobImage, Scope: GroupAll}, false},
	} {
		if got := c.g.Matches(user); got != c.want {
			t.Errorf("%s/%s: %v, want %v", c.g.Kind, c.g.Scope, got, c.want)
		}
	}
	root := user
	root.UserMode = false
	if !(JobGroup{Kind: JobSystem, Scope: GroupLinux}).Matches(root) {
		t.Error("a Linux system group leaves out a root agent")
	}
}

// No automatic update and no uninstall for an agent without root: the
// Agents page shows the manual update instead (U3).
func TestUserModeNoAutomaticUpdate(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "backupzit-agent_0.76.0_amd64.deb"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &Server{DistDir: dir}
	now := time.Now()
	root := Agent{ID: 1, OS: "Ubuntu 24.04.1 LTS", Arch: "amd64", Version: "0.75.0", LastSeen: &now}
	user := Agent{ID: 2, OS: "Ubuntu 24.04.1 LTS", Arch: "amd64", Version: "0.75.0", LastSeen: &now, UserMode: true}
	auto := s.availableUpdates([]Agent{root, user})
	if _, ok := auto[2]; ok || auto[1].Version != "0.76.0" {
		t.Errorf("automatic updates: %+v", auto)
	}
	manual := s.manualUpdates([]Agent{root, user})
	if _, ok := manual[1]; ok || manual[2].Version != "0.76.0" {
		t.Errorf("manual updates: %+v", manual)
	}
	if !canUninstall(root) || canUninstall(user) {
		t.Errorf("canUninstall: root %v, user mode %v", canUninstall(root), canUninstall(user))
	}
}
