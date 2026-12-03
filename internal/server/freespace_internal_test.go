package server

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/archiver"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// strayPack builds a repository with one backup, plus a pack that no index
// names and that no backup uses: what a backup leaves behind when it stops
// before writing its index. It returns the repository directory.
func strayPack(t *testing.T) string {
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
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "keep.txt"), []byte(strings.Repeat("keep ", 5000)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := archiver.Run(ctx, r, archiver.Options{Paths: []string{src}, Version: "test", NoParent: true}); err != nil {
		t.Fatal(err)
	}
	// The abandoned data: written and flushed, so the pack is on the storage,
	// but its index file is dropped again, as if the backup never finished.
	before := map[string]bool{}
	if entries, err := os.ReadDir(filepath.Join(repoDir, "index")); err == nil {
		for _, e := range entries {
			before[e.Name()] = true
		}
	}
	for i := 0; i < 4; i++ {
		if _, _, err := r.SaveBlob(ctx, repo.DataBlob, []byte(strings.Repeat("left over ", 2000))); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	indexed := map[string]bool{}
	entries, err := os.ReadDir(filepath.Join(repoDir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		indexed[e.Name()] = true
	}
	idx, err := os.ReadDir(filepath.Join(repoDir, "index"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range idx {
		if before[e.Name()] {
			continue
		}
		if err := os.Remove(filepath.Join(repoDir, "index", e.Name())); err != nil {
			t.Fatal(err)
		}
	}
	// Every pack is unindexed now; the one the backup uses is verified and
	// indexed again by prune itself, the one with the left over data is not
	// needed and goes.
	if packs := packCount(t, repoDir); packs < 2 {
		t.Fatalf("%d packs on the storage, want at least 2 (the backup and the left over data)", packs)
	}
	return repoDir
}

func packCount(t *testing.T, repoDir string) int {
	t.Helper()
	// Packs live in data/<two hex digits>/<id>.
	n := 0
	err := filepath.WalkDir(filepath.Join(repoDir, "data"), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			n++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestFreeUnusedSpaceCountsThenDeletes(t *testing.T) {
	ctx := context.Background()
	repoDir := strayPack(t)
	before := packCount(t, repoDir)

	var said []string
	say := func(s string) { said = append(said, s) }
	be, err := backend.OpenLocal(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := freeRepo(ctx, be, "pw", "file://repo", true, false, say); err != nil {
		t.Fatalf("dry run: %v", err)
	}
	_ = be.Close()
	if got := packCount(t, repoDir); got != before {
		t.Errorf("dry run deleted packs: %d before, %d after", before, got)
	}
	msg := strings.Join(said, "\n")
	if !strings.Contains(msg, "would free") {
		t.Errorf("dry run does not say what it would free: %q", msg)
	}
	if !strings.Contains(msg, "1 backups") {
		t.Errorf("the backup of the repository is not counted: %q", msg)
	}

	said = nil
	be, err = backend.OpenLocal(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()
	if err := freeRepo(ctx, be, "pw", "file://repo", false, false, say); err != nil {
		t.Fatalf("delete: %v", err)
	}
	msg = strings.Join(said, "\n")
	if got := packCount(t, repoDir); got >= before {
		t.Errorf("%d packs after the run, want fewer than %d", got, before)
	}
	if !strings.Contains(msg, "freed") {
		t.Errorf("the run does not report what it freed: %q", msg)
	}

	// The backup survived: it is still there and still opens.
	r, err := repo.Open(ctx, be, repo.Password("pw"))
	if err != nil {
		t.Fatalf("open after the run: %v", err)
	}
	defer r.Close()
	sns, err := r.ListSnapshots(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(sns) != 1 {
		t.Errorf("%d backups after the run, want 1", len(sns))
	}
}
