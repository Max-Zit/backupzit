//go:build windows

package imaging

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
)

// A delta clone writes only what differs: a target that already holds the
// source keeps its blocks, a changed block is copied again, and free space
// of the source's volume is neither read nor written. Auto mode comes to
// the same result and skips even the last short block.
func TestWriteClonedPartitionDeltaSkipsIdenticalBlocks(t *testing.T) {
	const bs = 4096
	// The source partition: ten and a quarter blocks; block 7 is free
	// space of its volume.
	const length = 10*bs + bs/4
	content := func(i int) []byte { return bytes.Repeat([]byte{byte('A' + i)}, bs) }
	srcFile := filepath.Join(t.TempDir(), "src.img")
	s, err := os.OpenFile(srcFile, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i := 0; i <= 10; i++ {
		if _, err := s.WriteAt(content(i), int64(i*bs)); err != nil {
			t.Fatal(err)
		}
	}
	used := UsedBlocks{true, true, true, true, true, true, true, false, true, true, true}

	dstFile := filepath.Join(t.TempDir(), "dst.img")
	f, err := os.OpenFile(dstFile, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt(bytes.Repeat([]byte{0x5a}, 3*bs+length+3*bs), 0); err != nil {
		t.Fatal(err)
	}
	w := partitionWrite{Src: &repo.PartitionImage{Number: 3, Offset: 0, Length: length, BlockSize: bs, Blocks: 11},
		Offset: 3 * bs, Length: length, Restore: true}

	// First run without delta: every used block is copied, the free one
	// keeps the disk's 0x5a.
	var st RestoreStats
	if err := writeClonedPartition(context.Background(), s, f, w, used, nil, 512, &st, func(uint64) {}, DeltaOff); err != nil {
		t.Fatal(err)
	}
	if wantN := uint64(9*bs + bs/4); st.BytesWritten != wantN {
		t.Fatalf("first run copied %d, want %d", st.BytesWritten, wantN)
	}
	want := cloneImageContent(content, 3*bs, length, used)
	if !cloneHasImage(t, f, want) {
		t.Fatal("the first run left the target different from the source")
	}

	// One block now differs on the target.
	if _, err := f.WriteAt(bytes.Repeat([]byte{0x5a}, bs), int64(3*bs+5*bs)); err != nil {
		t.Fatal(err)
	}
	st = RestoreStats{}
	var told uint64
	if err := writeClonedPartition(context.Background(), s, f, w, used, nil, 512, &st, func(n uint64) { told += n }, DeltaOn); err != nil {
		t.Fatal(err)
	}
	// Block 5 is copied again; the other used blocks were skipped, the
	// free one untouched.
	if wantN := uint64(bs); st.BytesWritten != wantN || told != wantN+8*bs+bs/4 {
		t.Errorf("delta run copied %d, reported %d; want %d", st.BytesWritten, told, wantN)
	}
	if !st.Delta || st.BytesScanned != 9*bs+bs/4 || st.BytesEqual != 8*bs+bs/4 {
		t.Errorf("delta %v, scanned %d, equal %d; want true, %d, %d", st.Delta, st.BytesScanned, st.BytesEqual, 9*bs+bs/4, 8*bs+bs/4)
	}
	if !cloneHasImage(t, f, want) {
		t.Error("the delta run left the target different from the source")
	}

	// Auto mode decides the same for this small partition: nothing to
	// write, the short last block included.
	st = RestoreStats{}
	if err := writeClonedPartition(context.Background(), s, f, w, used, nil, 512, &st, func(uint64) {}, DeltaAuto); err != nil {
		t.Fatal(err)
	}
	if !st.Delta || st.BytesWritten != 0 || st.BytesEqual != 9*bs+bs/4 {
		t.Errorf("auto run: delta %v, wrote %d, equal %d; want true, 0, %d", st.Delta, st.BytesWritten, st.BytesEqual, 9*bs+bs/4)
	}
	if !cloneHasImage(t, f, want) {
		t.Error("the auto run left the target different from the source")
	}
}

// cloneHasImage compares the whole target file with the copied content.
func cloneHasImage(t *testing.T, f *os.File, want []byte) bool {
	t.Helper()
	got := make([]byte, len(want))
	if _, err := f.ReadAt(got, 0); err != nil {
		t.Fatal(err)
	}
	return bytes.Equal(got, want)
}

// cloneImageContent lays out what a full copy writes: the source's blocks
// in their places (free blocks keep the disk's 0x5a), everything else
// 0x5a as the disk was before.
func cloneImageContent(content func(int) []byte, base, length uint64, used UsedBlocks) []byte {
	const bs = 4096
	d := bytes.Repeat([]byte{0x5a}, int(base+length+3*bs))
	for b, ok := range used {
		if !ok {
			continue // free space keeps the disk's 0x5a
		}
		start := base + uint64(b)*bs
		if start >= base+length {
			continue
		}
		end := min(start+bs, base+length)
		copy(d[start:end], content(b)[:end-start])
	}
	return d
}
