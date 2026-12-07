package agent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/max-zit/backupzit/internal/archiver"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// X2: a file backup of the folder with the agent's configuration leaves
// agent.json, the enrollments set aside next to it and a pending enrollment
// out; the other files of the folder (the log, a console's server.env on
// the same host) are backed up.
func TestBackupLeavesOwnConfigOut(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, "etc [x]", "backupzit") // glob characters in the path
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"agent.json", "agent.json.replaced-20261201-120000", "pending-enrollment.json", "agent.log", "server.env"} {
		if err := os.WriteFile(filepath.Join(cfgDir, n), []byte(n), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	be, err := backend.OpenLocal(filepath.Join(dir, "repo"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be, repo.Password("x2"))
	if err != nil {
		t.Fatal(err)
	}
	a := &Agent{ConfigPath: filepath.Join(cfgDir, "agent.json")}
	sn, err := archiver.Run(ctx, r, archiver.Options{Paths: []string{filepath.Dir(cfgDir)}, NoParent: true,
		Excludes: append([]string{"*.tmp"}, a.ownConfigExcludes()...)})
	if err != nil {
		t.Fatal(err)
	}
	// Walk down to the backupzit folder.
	tree, err := r.LoadTree(ctx, sn.Tree)
	if err != nil {
		t.Fatal(err)
	}
	for {
		if len(tree.Nodes) != 1 || tree.Nodes[0].Type != repo.NodeDir {
			break
		}
		name := tree.Nodes[0].Name
		if tree, err = r.LoadTree(ctx, *tree.Nodes[0].Subtree); err != nil {
			t.Fatal(err)
		}
		if name == "backupzit" {
			break
		}
	}
	var got []string
	for _, n := range tree.Nodes {
		got = append(got, n.Name)
	}
	if want := []string{"agent.log", "server.env"}; !slices.Equal(got, want) {
		t.Errorf("backed up %q, want %q", got, want)
	}
}

func TestConfigExcludes(t *testing.T) {
	got := configExcludes("/Library/Application Support/BackupZit/agent.json", "darwin")
	want := []string{
		"/Library/Application Support/BackupZit/agent.json",
		"/Library/Application Support/BackupZit/agent.json.*",
		"/Library/Application Support/BackupZit/pending-enrollment.json",
		"/System/Volumes/Data/Library/Application Support/BackupZit/agent.json",
		"/System/Volumes/Data/Library/Application Support/BackupZit/agent.json.*",
		"/System/Volumes/Data/Library/Application Support/BackupZit/pending-enrollment.json",
	}
	if !slices.Equal(got, want) {
		t.Errorf("darwin: %q", got)
	}
	if got := configExcludes(`C:\ProgramData\backupzit\agent.json`, "windows"); got[0] != `C:\ProgramData\backupzit\agent.json` || got[1] != `C:\ProgramData\backupzit\agent.json.*` || len(got) != 3 {
		t.Errorf("windows: %q", got)
	}
	if got := configExcludes("/etc/backupzit/agent.json", "linux"); len(got) != 3 || got[2] != "/etc/backupzit/pending-enrollment.json" {
		t.Errorf("linux: %q", got)
	}
	if got := configExcludes("/opt/a*b/agent.json", "linux"); got[0] != "/opt/a[*]b/agent.json" {
		t.Errorf("glob characters not escaped: %q", got)
	}
}
