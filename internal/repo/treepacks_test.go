package repo_test

import (
	"context"
	"crypto/rand"
	"strings"
	"sync"
	"testing"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// packSaverBackend records which packs the repository said hold trees.
type packSaverBackend struct {
	backend.Backend
	mu    sync.Mutex
	trees map[string]bool
	saves int
}

func (b *packSaverBackend) SavePack(ctx context.Context, name string, data []byte, hasTrees bool) error {
	b.mu.Lock()
	b.trees[name] = hasTrees
	b.saves++
	b.mu.Unlock()
	return b.Backend.Save(ctx, name, data)
}

func TestSeparateTreePacks(t *testing.T) {
	ctx := context.Background()
	local, err := backend.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	be := &packSaverBackend{Backend: local, trees: map[string]bool{}}
	r, err := repo.Init(ctx, be, repo.Password("pw"), repo.PackSize(1<<20))
	if err != nil {
		t.Fatal(err)
	}
	r.SetSeparateTreePacks(true)
	w, err := repo.NewBlobWriter(ctx, r, 3)
	if err != nil {
		t.Fatal(err)
	}
	var data []repo.ID
	for i := range 40 {
		buf := make([]byte, 50000+i)
		_, _ = rand.Read(buf)
		id, _, err := w.Save(ctx, repo.DataBlob, buf)
		if err != nil {
			t.Fatal(err)
		}
		data = append(data, id)
		if i%5 == 0 {
			tr := &repo.Tree{Nodes: []repo.Node{{Name: "f", Type: repo.NodeFile, Content: []repo.ID{id}}}}
			if _, err := w.SaveTree(ctx, tr); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.SaveTree(ctx, &repo.Tree{}); err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if be.saves < 3 {
		t.Fatalf("%d packs saved", be.saves)
	}
	treePacks := 0
	for name, hasTrees := range be.trees {
		id, err := repo.ParseID(name[strings.LastIndex(name, "/")+1:])
		if err != nil {
			t.Fatal(err)
		}
		blobs, err := r.ReadPackHeader(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range blobs {
			if (b.Type == repo.TreeBlob) != hasTrees {
				t.Fatalf("pack %s (trees %v) holds a %s blob", name, hasTrees, b.Type)
			}
		}
		if hasTrees {
			treePacks++
		}
	}
	if treePacks == 0 {
		t.Fatal("no tree pack")
	}
	for _, id := range data {
		if _, err := r.LoadBlob(ctx, repo.DataBlob, id); err != nil {
			t.Fatal(err)
		}
	}
	_ = r.Close()
}
