//go:build windows

package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/max-zit/backupzit/internal/archiver"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/fsutil"
	"github.com/max-zit/backupzit/internal/repo"
)

// X2: a job that names the agent's folder by its 8.3 short name
// (C:\PROGRA~3\backupzit) still leaves agent.json out: the source is backed
// up by its long name, which the exclusions and the console's checks know.
func TestBackupLeavesOwnConfigOutByShortName(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, "ProgramData Long", "backupzit")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"agent.json", "agent.log"} {
		if err := os.WriteFile(filepath.Join(cfgDir, n), []byte(n), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	src := filepath.Dir(cfgDir)
	in, _ := windows.UTF16PtrFromString(src)
	buf := make([]uint16, 1024)
	n, err := windows.GetShortPathName(in, &buf[0], uint32(len(buf)))
	short := windows.UTF16ToString(buf[:n])
	if err != nil || n == 0 || !strings.Contains(short, "~") {
		t.Skipf("8.3 short names are off on this volume (%v)", err)
	}
	paths := longPaths([]string{short, src})
	if len(paths) != 1 || !strings.EqualFold(paths[0], fsutil.LongPath(src)) {
		t.Fatalf("longPaths = %q", paths)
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
	sn, err := archiver.Run(ctx, r, archiver.Options{Paths: paths, NoParent: true, Excludes: a.ownConfigExcludes()})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	var walk func(id repo.ID)
	walk = func(id repo.ID) {
		tree, err := r.LoadTree(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		for _, nd := range tree.Nodes {
			names = append(names, nd.Name)
			if nd.Type == repo.NodeDir && nd.Subtree != nil {
				walk(*nd.Subtree)
			}
		}
	}
	walk(sn.Tree)
	got := strings.Join(names, "|")
	if strings.Contains(got, "agent.json") || !strings.Contains(got, "agent.log") || strings.Contains(got, "~") {
		t.Errorf("backed up %s", got)
	}
}
