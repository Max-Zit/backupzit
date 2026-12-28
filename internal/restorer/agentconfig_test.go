package restorer_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/fsutil"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/restorer"
)

// agentConfigSnapshot saves etc/hosts and etc/backupzit with the agent's
// configuration files and one other file, as a backup of / made before
// 0.71 holds them.
func agentConfigSnapshot(t *testing.T) (*repo.Repository, *repo.Snapshot) {
	t.Helper()
	ctx := context.Background()
	be, err := backend.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	file := func(name string) repo.Node {
		data := []byte("content of " + name)
		blob, _, err := r.SaveBlob(ctx, repo.DataBlob, data)
		if err != nil {
			t.Fatal(err)
		}
		return repo.Node{Name: name, Type: repo.NodeFile, Mode: 0o600, Size: uint64(len(data)), Content: []repo.ID{blob}}
	}
	dir := func(name string, nodes ...repo.Node) repo.Node {
		tr := &repo.Tree{Nodes: nodes}
		tr.Sort() // Find searches sorted names
		id, err := r.SaveTree(ctx, tr)
		if err != nil {
			t.Fatal(err)
		}
		return repo.Node{Name: name, Type: repo.NodeDir, Mode: 0o755 | uint32(os.ModeDir), Subtree: &id}
	}
	etc := dir("etc", file("hosts"), dir("backupzit",
		file("agent.json"), file("agent.json.replaced-20261201-120000"), file("pending-enrollment.json"), file("server.env")))
	root, err := r.SaveTree(ctx, &repo.Tree{Nodes: []repo.Node{etc}})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	return r, &repo.Snapshot{Tree: root}
}

// X2: a restore the console asks for leaves the agent's configuration of an
// older backup out, listed as skipped; everything else of the folder comes
// back. Without the option (a system restore) the files are restored.
func TestRestoreSkipsAgentConfig(t *testing.T) {
	r, sn := agentConfigSnapshot(t)
	ctx := context.Background()
	exists := func(base, rel string) bool {
		_, err := os.Lstat(filepath.Join(base, filepath.FromSlash(rel)))
		return err == nil
	}

	dst := t.TempDir()
	st, err := restorer.Run(ctx, r, sn, restorer.Options{Target: dst, SkipAgentConfig: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"etc/hosts", "etc/backupzit/server.env"} {
		if !exists(dst, rel) {
			t.Errorf("%s was not restored", rel)
		}
	}
	for _, rel := range []string{"etc/backupzit/agent.json", "etc/backupzit/agent.json.replaced-20261201-120000", "etc/backupzit/pending-enrollment.json"} {
		if exists(dst, rel) {
			t.Errorf("%s was restored", rel)
		}
	}
	if len(st.Errors) != 3 || !strings.Contains(st.Errors[0], "BackupZit agent") {
		t.Errorf("errors = %q, want the 3 skipped configuration files", st.Errors)
	}

	all := t.TempDir()
	st, err = restorer.Run(ctx, r, sn, restorer.Options{Target: all})
	if err != nil {
		t.Fatal(err)
	}
	if !exists(all, "etc/backupzit/agent.json") || len(st.Errors) != 0 {
		t.Errorf("without SkipAgentConfig agent.json should be restored (errors %q)", st.Errors)
	}

	// Into a new folder beside the original, below a folder that was named.
	beside, err := fsutil.OpenFolder(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer beside.Close()
	if _, err := restorer.Run(ctx, r, sn, restorer.Options{Into: beside, From: []string{"etc"}, Include: []string{"/etc/backupzit"}, SkipAgentConfig: true}); err != nil {
		t.Fatal(err)
	}
	if !exists(beside.Path(), "backupzit/server.env") || exists(beside.Path(), "backupzit/agent.json") || exists(beside.Path(), "backupzit/pending-enrollment.json") {
		t.Error("beside the original: the agent's secret was restored, or nothing")
	}

	// Ticked on its own, nothing is restored.
	if _, err := restorer.Run(ctx, r, sn, restorer.Options{Target: t.TempDir(), Include: []string{"/etc/backupzit/agent.json"}, SkipAgentConfig: true}); err == nil || !strings.Contains(err.Error(), "BackupZit agent") {
		t.Errorf("restoring only agent.json: err = %v", err)
	}
}
