package imaging

import (
	"bytes"
	"compress/bzip2"
	"encoding/binary"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

// 0.80 S11: a folder whose index claims exabytes is refused; go-ntfs would
// try every 4 KiB of it.
func TestNTFSIndexSize(t *testing.T) {
	f, err := os.Open("testdata/links-streams.ntfs.bz2")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	img, err := io.ReadAll(bzip2.NewReader(f))
	if err != nil {
		t.Fatal(err)
	}
	le := binary.LittleEndian
	cluster := int(le.Uint16(img[11:])) * int(img[13])
	record := 1 << 10
	if n := int8(img[0x40]); n > 0 {
		record = int(n) * cluster
	} else if n < 0 {
		record = 1 << -n
	}
	root := img[int(le.Uint64(img[0x30:]))*cluster+rootRecord*record:][:record]
	patched := false
	for off := int(le.Uint16(root[0x14:])); off+0x38 < record && le.Uint32(root[off:]) != 0xffffffff; off += int(le.Uint32(root[off+4:])) {
		if le.Uint32(root[off:]) == 0xA0 {
			le.PutUint64(root[off+0x30:], 1<<62)
			patched = true
		}
	}
	if !patched {
		t.Fatal("the root folder has no index allocation")
	}
	v, err := OpenNTFS(bytes.NewReader(img))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := v.List(`\`); err == nil || !strings.Contains(err.Error(), "damaged NTFS folder") {
			t.Errorf("list: %v", err)
		}
		if _, err := v.open(`\ads.txt`); err == nil || !strings.Contains(err.Error(), "damaged NTFS folder") {
			t.Errorf("open: %v", err)
		}
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("listing the folder does not end")
	}
}
