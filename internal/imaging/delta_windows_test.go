//go:build windows

package imaging

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// A delta restore writes only what differs: a target that already holds
// the image keeps its blocks, a changed block is written again, and a
// block whose stored blob is longer than what is written is always
// written (the compare misses). Auto mode comes to the same result.
func TestWritePartitionDeltaSkipsIdenticalBlocks(t *testing.T) {
	ctx := context.Background()
	be, err := backend.OpenLocal(filepath.Join(t.TempDir(), "repo"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	const bs, blocks = 4096, 14
	ids := make([]repo.ID, blocks)
	for i := range ids {
		if i == 2 || i == 7 {
			continue // null blocks
		}
		if ids[i], _, err = r.SaveBlob(ctx, repo.DataBlob, bytes.Repeat([]byte{byte('A' + i)}, bs)); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	// The partition starts at 12 KiB and ends a quarter into block 10. The
	// whole disk is 0x5a before the restore.
	const base, length = 3 * bs, 10*bs + bs/4
	img := filepath.Join(t.TempDir(), "disk.img")
	f, err := os.OpenFile(img, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	want := deltaImageContent(ids, base, length)
	if _, err := f.WriteAt(bytes.Repeat([]byte{0x5a}, len(want)), 0); err != nil {
		t.Fatal(err)
	}
	w := partitionWrite{Src: &repo.PartitionImage{Number: 3, BlockSize: bs, Length: length, Blocks: blocks},
		Offset: base, Length: length, Restore: true}

	// First run without delta: everything is written, null blocks left.
	var st RestoreStats
	if err := writePartition(ctx, r, f, w, ids, nil, 512, &st, func(uint64) {}, nil); err != nil {
		t.Fatal(err)
	}
	if wantN := uint64(8*bs + bs/4); st.BytesWritten != wantN {
		t.Fatalf("first run wrote %d, want %d", st.BytesWritten, wantN)
	}
	if !deltaHasImage(t, f, want) {
		t.Fatal("the first run left the target different from the image")
	}

	// One block now differs on the target.
	if _, err := f.WriteAt(bytes.Repeat([]byte{0x5a}, bs), int64(base+5*bs)); err != nil {
		t.Fatal(err)
	}
	st = RestoreStats{}
	var told uint64
	if err := writePartition(ctx, r, f, w, ids, nil, 512, &st, func(n uint64) { told += n }, &deltaRun{mode: DeltaOn}); err != nil {
		t.Fatal(err)
	}
	// Block 5 is back, plus the last quarter block, whose stored blob (4
	// KiB) is longer than what fits, so the compare misses and it is
	// written; the seven other stored blocks were skipped. The progress counts
	// the skipped blocks as done, so it reaches the total.
	if wantN := uint64(bs + bs/4); st.BytesWritten != wantN || told != wantN+7*bs {
		t.Errorf("delta run wrote %d, reported %d; want %d and %d", st.BytesWritten, told, wantN, wantN+7*bs)
	}
	if !st.Delta || st.BytesScanned != 8*bs+bs/4 || st.BytesEqual != 7*bs {
		t.Errorf("delta %v, scanned %d, equal %d; want true, %d, %d", st.Delta, st.BytesScanned, st.BytesEqual, 8*bs+bs/4, 7*bs)
	}
	if !deltaHasImage(t, f, want) {
		t.Error("the delta run left the target different from the image")
	}

	// Auto mode decides the same for this small partition: the eight
	// equal blocks are skipped, the last quarter block is written again.
	st = RestoreStats{}
	if err := writePartition(ctx, r, f, w, ids, nil, 512, &st, func(uint64) {}, &deltaRun{mode: DeltaAuto}); err != nil {
		t.Fatal(err)
	}
	if !st.Delta || st.BytesWritten != bs/4 || st.BytesEqual != 8*bs {
		t.Errorf("auto run: delta %v, wrote %d, equal %d; want true, %d, %d", st.Delta, st.BytesWritten, st.BytesEqual, bs/4, 8*bs)
	}
	if !deltaHasImage(t, f, want) {
		t.Error("the auto run left the target different from the image")
	}
}

// deltaHasImage compares the whole target file with the image content.
func deltaHasImage(t *testing.T, f *os.File, want []byte) bool {
	t.Helper()
	got := make([]byte, len(want))
	if _, err := f.ReadAt(got, 0); err != nil {
		t.Fatal(err)
	}
	return bytes.Equal(got, want)
}

// deltaImageContent lays out what a full restore writes: the stored blocks
// in their places, everything else 0x5a as the disk was before.
func deltaImageContent(ids []repo.ID, base, length uint64) []byte {
	const bs = 4096
	d := bytes.Repeat([]byte{0x5a}, int(base+length+3*bs))
	for b, id := range ids {
		if id.IsNull() {
			continue
		}
		start := base + uint64(b)*bs
		if start >= base+length {
			continue
		}
		end := min(start+bs, base+length)
		copy(d[start:end], bytes.Repeat([]byte{byte('A' + b)}, int(end-start)))
	}
	return d
}
