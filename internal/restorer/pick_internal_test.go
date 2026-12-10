package restorer

import (
	"context"
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// pickRepo saves a snapshot of folders d0..d9 with six files each (sizes
// 10+i, the smallest, 3 bytes, deep in the last folder) and returns the
// files in walk order as joined paths.
func pickRepo(t *testing.T) (*repo.Repository, *repo.Snapshot, []string) {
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
	t.Cleanup(func() { r.Close() })
	var top []repo.Node
	for d := 0; d < 10; d++ {
		var nodes []repo.Node
		for f := 0; f < 6; f++ {
			size := uint64(10 + d*6 + f)
			if d == 9 && f == 5 {
				size = 3
			}
			nodes = append(nodes, repo.Node{Name: fmt.Sprintf("f%d", f), Type: repo.NodeFile, Size: size})
		}
		id, err := r.SaveTree(ctx, &repo.Tree{Nodes: nodes})
		if err != nil {
			t.Fatal(err)
		}
		top = append(top, repo.Node{Name: fmt.Sprintf("d%d", d), Type: repo.NodeDir, Subtree: &id})
	}
	root, err := r.SaveTree(ctx, &repo.Tree{Nodes: top})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	sn := &repo.Snapshot{Tree: root}
	var order []string
	if err := r.WalkTree(ctx, root, func(dir []string, n *repo.Node) error {
		if n.Type == repo.NodeFile {
			order = append(order, strings.Join(append(dir[:len(dir):len(dir)], n.Name), "/"))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return r, sn, order
}

// #155: the restore test picks from all files of a snapshot, each with the
// same chance, not only from the first ones walked (the first 200,000).
func TestPickFilesFromAllFiles(t *testing.T) {
	old := sampleKeep
	sampleKeep = 5
	t.Cleanup(func() { sampleKeep = old })
	r, sn, order := pickRepo(t)
	ctx := context.Background()
	pos := map[string]int{}
	for i, p := range order {
		pos[p] = i
	}

	include, candidates, err := pickFiles(ctx, r, sn, SampleOptions{Files: 5}, rand.New(rand.NewSource(1)))
	if err != nil {
		t.Fatal(err)
	}
	if candidates != 60 || len(include) != 5 {
		t.Fatalf("%d candidates, %d picked, want 60 and 5", candidates, len(include))
	}
	beyond := false
	for _, c := range include {
		beyond = beyond || pos[strings.Join(c, "/")] >= sampleKeep
	}
	if !beyond {
		t.Errorf("all picks among the first %d files walked: %v", sampleKeep, include)
	}

	// Over many runs every file is picked.
	picked := map[string]int{}
	for seed := int64(0); seed < 3000; seed++ {
		include, _, err := pickFiles(ctx, r, sn, SampleOptions{Files: 1}, rand.New(rand.NewSource(seed)))
		if err != nil {
			t.Fatal(err)
		}
		picked[strings.Join(include[0], "/")]++
	}
	for _, p := range order {
		if picked[p] == 0 {
			t.Errorf("%s (position %d) never picked in 3000 runs", p, pos[p])
		}
	}
}

// MaxBytes still holds, and when no file fits, the smallest file of the
// whole snapshot is taken, even when the sample does not hold it (#128).
func TestPickFilesMaxBytesAndSmallest(t *testing.T) {
	old := sampleKeep
	sampleKeep = 3
	t.Cleanup(func() { sampleKeep = old })
	r, sn, _ := pickRepo(t)
	ctx := context.Background()
	for seed := int64(0); seed < 20; seed++ {
		include, _, err := pickFiles(ctx, r, sn, SampleOptions{Files: 5, MaxBytes: 2}, rand.New(rand.NewSource(seed)))
		if err != nil {
			t.Fatal(err)
		}
		if len(include) != 1 || strings.Join(include[0], "/") != "d9/f5" {
			t.Fatalf("seed %d: picked %v, want only the smallest file d9/f5", seed, include)
		}
		include, _, err = pickFiles(ctx, r, sn, SampleOptions{Files: 5, MaxBytes: 30}, rand.New(rand.NewSource(seed)))
		if err != nil {
			t.Fatal(err)
		}
		if len(include) == 0 {
			t.Fatalf("seed %d: nothing picked", seed)
		}
	}
	if include, _, err := pickFiles(ctx, r, sn, SampleOptions{Files: 0}, rand.New(rand.NewSource(1))); err != nil || len(include) != 0 {
		t.Fatalf("Files 0: picked %v, %v", include, err)
	}
}
