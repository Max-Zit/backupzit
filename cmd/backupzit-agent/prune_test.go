package main

import (
	"context"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/archiver"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/checker"
	"github.com/max-zit/backupzit/internal/repo"
)

// randomBytes is incompressible test data.
func randomBytes(seed uint64, n int) []byte {
	b := make([]byte, n)
	rng := rand.New(rand.NewPCG(seed, seed+1))
	for i := range b {
		b[i] = byte(rng.Uint32())
	}
	return b
}

// cliRepo is a local repository (password "pw") with three backups of a
// folder whose file changes each time; the second is made by console job 5.
func cliRepo(t *testing.T) (string, []*repo.Snapshot) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	repoDir := filepath.Join(dir, "repo")
	be, err := backend.OpenLocal(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be, repo.Password("pw"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	var sns []*repo.Snapshot
	for i := 0; i < 3; i++ {
		if err := os.WriteFile(filepath.Join(src, "f.bin"), randomBytes(uint64(i), 3<<20), 0o600); err != nil {
			t.Fatal(err)
		}
		var tags []string
		if i == 1 {
			tags = []string{"job:5", "run:9"}
		}
		sn, err := archiver.Run(ctx, r, archiver.Options{Paths: []string{src}, Version: "test", NoParent: true, Tags: tags})
		if err != nil {
			t.Fatal(err)
		}
		sns = append(sns, sn)
		time.Sleep(10 * time.Millisecond)
	}
	return repoDir, sns
}

// files lists the files below dir/sub.
func files(t *testing.T, dir, sub string) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	_ = filepath.WalkDir(filepath.Join(dir, sub), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			out[p] = true
		}
		return nil
	})
	return out
}

// checkRepo runs the data check on the repository.
func checkRepo(t *testing.T, repoDir string) {
	t.Helper()
	ctx := context.Background()
	be, err := backend.OpenLocal(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Open(ctx, be, repo.Password("pw"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	res, err := checker.Run(ctx, r, checker.Options{ReadData: true})
	if err != nil || !res.OK() {
		t.Fatalf("check: %v %v", err, res.Errors)
	}
}

// #98: snapshot remove shows what would go and the space without --yes,
// and with it removes the snapshot and frees the space only it used; a
// snapshot of a console job gets the console note.
func TestSnapshotRemove(t *testing.T) {
	ctx := context.Background()
	repoDir, sns := cliRepo(t)
	packs := files(t, repoDir, "data")
	args := []string{"remove", "--repo", repoDir, "--password", "pw", sns[0].ID.Short(), sns[1].ID.String()}

	out, err := captureStdout(t, func() error { return cmdSnapshot(ctx, args) })
	if err != nil {
		t.Fatalf("dry run: %v\n%s", err, out)
	}
	for _, want := range []string{"would remove snapshot " + sns[0].ID.Short(), "would remove snapshot " + sns[1].ID.Short() + " of ",
		"(made by console job 5)", "remove backups in the console", "removing 2 snapshots would free about 6.0 MiB", "run again with --yes"} {
		if !strings.Contains(out, want) {
			t.Errorf("dry run output lacks %q:\n%s", want, out)
		}
	}
	if n := len(files(t, repoDir, "snapshots")); n != 3 {
		t.Fatalf("the dry run removed snapshots: %d left", n)
	}
	if after := files(t, repoDir, "data"); len(after) != len(packs) {
		t.Fatalf("the dry run changed the packs: %d, before %d", len(after), len(packs))
	}

	out, err = captureStdout(t, func() error { return cmdSnapshot(ctx, append(args[:5:5], "--yes", sns[0].ID.Short())) })
	if err != nil {
		t.Fatalf("remove: %v\n%s", err, out)
	}
	if !strings.Contains(out, "removing snapshot "+sns[0].ID.Short()) || !strings.Contains(out, "removed 1 snapshots, freed 3.0 MiB") || strings.Contains(out, "console job") {
		t.Errorf("remove output:\n%s", out)
	}
	if n := len(files(t, repoDir, "snapshots")); n != 2 {
		t.Fatalf("%d snapshots left, want 2", n)
	}
	checkRepo(t, repoDir)

	// Refused: an option after the IDs, "latest", a prefix too short, an
	// unknown snapshot.
	if _, err := captureStdout(t, func() error { return cmdSnapshot(ctx, append(args[:5:5], sns[2].ID.Short(), "--yes")) }); err == nil || !strings.Contains(err.Error(), "options before") {
		t.Errorf("--yes after the ID: %v", err)
	}
	for _, ref := range []string{"latest", "ab12"} {
		if _, err := captureStdout(t, func() error { return cmdSnapshot(ctx, append(args[:5:5], "--yes", ref)) }); err == nil || !strings.Contains(err.Error(), "first 8 characters") {
			t.Errorf("snapshot %q: %v", ref, err)
		}
	}
	if _, err := captureStdout(t, func() error {
		return cmdSnapshot(ctx, append(args[:5:5], "--yes", sns[2].ID.Short(), "00000000"))
	}); err == nil || !strings.Contains(err.Error(), "nothing was removed") {
		t.Errorf("unknown snapshot: %v", err)
	}
	if n := len(files(t, repoDir, "snapshots")); n != 2 {
		t.Fatalf("a snapshot went although another was unknown: %d left", n)
	}
}

// #98: prune shows what it would free without --yes (a backup that failed
// on a full storage left a pack no index lists) and deletes it with --yes.
func TestPrune(t *testing.T) {
	ctx := context.Background()
	repoDir, _ := cliRepo(t)
	// What a backup that failed leaves: a pack that reached the storage,
	// but no index file lists it.
	be, err := backend.OpenLocal(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Open(ctx, be, repo.Password("pw"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.SaveBlob(ctx, repo.DataBlob, randomBytes(99, 17<<20)); err != nil {
		t.Fatal(err)
	}
	_ = r.Close() // waits for the upload, writes no index
	packs := files(t, repoDir, "data")
	args := []string{"--repo", repoDir, "--password", "pw"}

	for _, dry := range [][]string{nil, {"--dry-run"}} {
		out, err := captureStdout(t, func() error { return cmdPrune(ctx, append(append([]string(nil), args...), dry...)) })
		if err != nil {
			t.Fatalf("prune %v: %v\n%s", dry, err, out)
		}
		if !strings.Contains(out, "3 snapshots") || !strings.Contains(out, "would free about 17.0 MiB (1 packs to delete, 0 to repack)") || !strings.Contains(out, "run again with --yes") {
			t.Errorf("prune %v output:\n%s", dry, out)
		}
		if after := files(t, repoDir, "data"); len(after) != len(packs) {
			t.Fatalf("the dry run deleted packs")
		}
	}
	if _, err := captureStdout(t, func() error { return cmdPrune(ctx, append(args, "--dry-run", "--yes")) }); err == nil {
		t.Error("--dry-run with --yes was taken")
	}
	out, err := captureStdout(t, func() error { return cmdPrune(ctx, append(args, "--yes")) })
	if err != nil {
		t.Fatalf("prune --yes: %v\n%s", err, out)
	}
	if !strings.Contains(out, "freed 17.0 MiB (1 packs deleted, 0 repacked)") {
		t.Errorf("prune --yes output:\n%s", out)
	}
	if after := files(t, repoDir, "data"); len(after) != len(packs)-1 {
		t.Fatalf("%d packs after the prune, want %d", len(after), len(packs)-1)
	}
	checkRepo(t, repoDir)
	out, err = captureStdout(t, func() error { return cmdPrune(ctx, args) })
	if err != nil || !strings.Contains(out, "would free nothing") || strings.Contains(out, "--yes") {
		t.Errorf("prune of a clean repository: %v\n%s", err, out)
	}
}

// #98: both refuse while a backup or another prune holds the repository,
// on immutable storage and on a read-only view, and change nothing.
func TestSnapshotRemoveAndPruneRefuse(t *testing.T) {
	ctx := context.Background()
	old := cliLockWait
	cliLockWait = 0
	t.Cleanup(func() { cliLockWait = old })
	repoDir, sns := cliRepo(t)
	args := []string{"--repo", repoDir, "--password", "pw"}
	remove := func(extra ...string) error {
		_, err := captureStdout(t, func() error {
			return cmdSnapshot(ctx, append(append([]string{"remove"}, args...), append(extra, "--yes", sns[0].ID.Short())...))
		})
		return err
	}
	prune := func(extra ...string) error {
		_, err := captureStdout(t, func() error { return cmdPrune(ctx, append(append(append([]string(nil), args...), extra...), "--yes")) })
		return err
	}

	be, err := backend.OpenLocal(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Open(ctx, be, repo.Password("pw"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for _, exclusive := range []bool{false, true} { // a backup, a prune
		lock, err := r.Lock(ctx, exclusive, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := remove(); err == nil || !strings.Contains(err.Error(), "in use by a backup, prune or check") {
			t.Errorf("snapshot remove while locked (exclusive %v): %v", exclusive, err)
		}
		if err := prune(); err == nil || !strings.Contains(err.Error(), "in use by a backup, prune or check") {
			t.Errorf("prune while locked (exclusive %v): %v", exclusive, err)
		}
		_ = lock.Unlock()
	}
	for _, extra := range [][]string{{"--s3-lock-days", "7"}} {
		if err := remove(extra...); err == nil || !strings.Contains(err.Error(), "immutable storage") {
			t.Errorf("snapshot remove %v: %v", extra, err)
		}
		if err := prune(extra...); err == nil || !strings.Contains(err.Error(), "immutable storage") {
			t.Errorf("prune %v: %v", extra, err)
		}
	}
	// A hardened repository is refused before anything is contacted.
	if _, err := captureStdout(t, func() error {
		return cmdPrune(ctx, []string{"--repo", "hardened://192.0.2.1:8500/pc1", "--yes"})
	}); err == nil || !strings.Contains(err.Error(), "immutable storage") {
		t.Errorf("prune of a hardened repository: %v", err)
	}
	if err := prune("--as-of", "2026-10-01"); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Errorf("prune --as-of: %v", err)
	}
	if n := len(files(t, repoDir, "snapshots")); n != 3 {
		t.Fatalf("a refused command removed snapshots: %d left", n)
	}
}
