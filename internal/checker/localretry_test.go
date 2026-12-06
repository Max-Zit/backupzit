package checker_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/checker"
	"github.com/max-zit/backupzit/internal/repo"
)

// On a local disk a pack whose hash does not fit is damaged for good: reading
// it three times with pauses only made the check wait (30 s per pack with the
// default pause). The retries stay for storage reached over a network.
func TestLocalDamagedPackIsNotReadAgain(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	be, err := backend.OpenLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := r.SaveBlob(ctx, repo.DataBlob, []byte("some data that ends up in a pack, long enough to flip a byte in"))
	if err != nil {
		t.Fatal(err)
	}
	tree, err := r.SaveTree(ctx, &repo.Tree{Nodes: []repo.Node{{Name: "f", Type: repo.NodeFile, Content: []repo.ID{id}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := r.SaveSnapshot(ctx, &repo.Snapshot{Time: time.Now(), Tree: tree}); err != nil {
		t.Fatal(err)
	}
	packs, err := r.ListPacks(ctx)
	if err != nil || len(packs) == 0 {
		t.Fatalf("packs %v %v", packs, err)
	}
	for _, p := range packs {
		file := filepath.Join(dir, "data", p.String()[:2], p.String())
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		b[len(b)/3] ^= 0xff
		if err := os.WriteFile(file, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const pause = 400 * time.Millisecond // three tries would wait 0.4 s + 0.8 s per pack
	start := time.Now()
	res, err := checker.Run(ctx, r, checker.Options{ReadData: true, RetryPause: pause})
	if err != nil {
		t.Fatal(err)
	}
	took := time.Since(start)
	if res.OK() || len(res.Damaged) == 0 {
		t.Fatalf("the flipped byte was not found: %+v", res)
	}
	if took > 3*pause/2 {
		t.Errorf("took %v: a damaged pack on a local disk was read again after pauses", took)
	}
}
