package imaging

import (
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
)

// cloneDiskImage writes the source disk as the restore machinery sees a
// backup: one entry per partition, with the geometry of the copy and the
// method of the bitmap (used blocks, or everything).
func TestCloneDiskImage(t *testing.T) {
	d := Disk{Number: 2, Model: "Samsung", Size: 8 << 30, SectorSize: 512, Style: StyleGPT, GPTDiskID: "C6552194-B882-49DD-884D-1100B1A5FE52",
		Partitions: []Partition{
			{Number: 1, Offset: 1 << 20, Length: 300 << 20, GPTType: GPTTypeEFI, FileSystem: "FAT32"},
			{Number: 2, Offset: 301 << 20, Length: 7 << 30, GPTType: GPTTypeBasicData, FileSystem: "NTFS"},
		}}
	used := map[int]UsedBlocks{2: {true, false, true}}
	img := cloneDiskImage(&d, used)
	if img.Number != 2 || img.Style != StyleGPT || img.SectorSize != 512 || img.Size != 8<<30 {
		t.Errorf("image head: %+v", img)
	}
	if len(img.Partitions) != 2 {
		t.Fatalf("got %d partitions, want 2", len(img.Partitions))
	}
	// Partition 1 has no bitmap: copied in full.
	p := &img.Partitions[0]
	if !p.Included || p.Method != "full" || p.Source != "live" || p.BlockSize != BlockSize {
		t.Errorf("partition 1: %+v", p)
	}
	if p.Blocks != (300<<20+BlockSize-1)/BlockSize || p.StoredBytes != p.Blocks*BlockSize {
		t.Errorf("partition 1: blocks %d, stored %d", p.Blocks, p.StoredBytes)
	}
	// Partition 2 copies its used blocks only.
	p = &img.Partitions[1]
	if p.Method != "used-blocks" || p.StoredBytes != 2*BlockSize {
		t.Errorf("partition 2: method %q, stored %d; want used-blocks, %d", p.Method, p.StoredBytes, 2*BlockSize)
	}
	if p.GPTType != GPTTypeBasicData || p.FileSystem != "NTFS" {
		t.Errorf("partition 2: %+v", p)
	}
}

// cloneCandidates mirrors the copy loop: free blocks are neither read nor
// written, blocks past the target partition are not written, and a block
// cut by a shrink cannot be compared.
func TestCloneCandidates(t *testing.T) {
	const bs = 1 << 20
	src := &repo.PartitionImage{Number: 1, BlockSize: bs, Length: 10*bs + bs/2, Blocks: 11}
	// A partition restored a little smaller, so it ends a quarter into
	// block 10; blocks 3 and 9 are free space.
	used := UsedBlocks{true, true, true, false, true, true, true, true, true, false, true}
	w := partitionWrite{Src: src, Offset: 7 * bs, Length: 10*bs + bs/4, Restore: true}
	cand := cloneCandidates(w, used)
	want := []deltaCandidate{}
	for _, b := range []int{0, 1, 2, 4, 5, 6, 7, 8, 10} {
		n := uint64(bs)
		if b == 10 {
			n = bs / 2 // the last block of the source partition
		}
		full := uint64(b)*bs+n <= w.Length
		if !full {
			n = w.Length - uint64(b)*bs // cut by the shrink
		}
		want = append(want, deltaCandidate{b: b, rel: uint64(b) * bs, n: n, full: full})
	}
	if len(cand) != len(want) {
		t.Fatalf("got %d candidates %+v, want %d", len(cand), cand, len(want))
	}
	for i := range want {
		if cand[i] != want[i] {
			t.Errorf("candidate %d: got %+v, want %+v", i, cand[i], want[i])
		}
	}
	if cand[8].b != 10 || cand[8].full || cand[8].n != bs/4 {
		t.Errorf("block 10: cut by the shrink, got %+v", cand[8])
	}
	// Without a bitmap every block is a candidate, the free ones included.
	cand = cloneCandidates(w, nil)
	if len(cand) != 11 { // blocks 0-10; block 10 is cut but written
		t.Errorf("got %d candidates without a bitmap, want 11", len(cand))
	}
}
