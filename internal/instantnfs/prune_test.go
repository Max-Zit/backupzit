package instantnfs

import (
	"bytes"
	"context"
	"math/rand/v2"
	"path/filepath"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/imaging"
	"github.com/max-zit/backupzit/internal/repo"
)

// A VM runs from its backup (through the reader the NBD server of Proxmox
// uses as well) while another computer prunes the repository: the prune
// keeps the backup's blocks but stores them in new packs, and the disk stays
// readable to its end.
func TestDiskStaysReadableDuringPrune(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	open := func(create bool) *repo.Repository {
		be, err := backend.OpenLocal(dir)
		if err != nil {
			t.Fatal(err)
		}
		var r *repo.Repository
		if create {
			r, err = repo.Init(ctx, be)
		} else {
			r, err = repo.Open(ctx, be)
		}
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = r.Close() })
		return r
	}
	w := open(true)
	const bs, blocks = 64 << 10, 80
	rnd := rand.New(rand.NewPCG(3, 4))
	disk := make([]byte, bs*blocks)
	for i := range disk {
		disk[i] = byte(rnd.Uint32())
	}
	ids := make([]repo.ID, blocks)
	for i := range ids {
		var err error
		if ids[i], _, err = w.SaveBlob(ctx, repo.DataBlob, disk[i*bs:(i+1)*bs]); err != nil {
			t.Fatal(err)
		}
		// Data of a backup that is removed later, in the same packs.
		junk := bytes.Clone(disk[i*bs : (i+1)*bs])
		junk[0]++
		if _, _, err := w.SaveBlob(ctx, repo.DataBlob, junk); err != nil {
			t.Fatal(err)
		}
	}
	maps, err := w.SaveBlockMap(ctx, ids)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := w.SaveTree(ctx, &repo.Tree{})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	part := repo.PartitionImage{Number: 1, Length: bs * blocks, Included: true, BlockSize: bs, Blocks: blocks, Maps: maps}
	if _, err := w.SaveSnapshot(ctx, &repo.Snapshot{Time: time.Now(), Tree: tree,
		Images: []repo.DiskImage{{Size: bs * blocks, Partitions: []repo.PartitionImage{part}}}}); err != nil {
		t.Fatal(err)
	}

	pr, err := imaging.NewPartitionReader(ctx, open(false), &part)
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	o, err := OpenOverlay(pr, pr.Size(), filepath.Join(work, "disk"), filepath.Join(work, "map"))
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	got := make([]byte, bs)
	if _, err := o.ReadAt(got, 0); err != nil || !bytes.Equal(got, disk[:bs]) {
		t.Fatalf("before the prune: %v", err)
	}

	st, err := open(false).Prune(ctx, repo.PruneOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if st.PacksRepacked == 0 {
		t.Fatalf("setup: the prune moved nothing: %+v", st)
	}
	for i := range blocks {
		if _, err := o.ReadAt(got, int64(i*bs)); err != nil || !bytes.Equal(got, disk[i*bs:(i+1)*bs]) {
			t.Fatalf("block %d after the prune: %v", i, err)
		}
	}
	// A first write into a block copies the rest of it from the backup.
	if _, err := o.WriteAt([]byte("x"), 5); err != nil {
		t.Errorf("write after the prune: %v", err)
	}
}
