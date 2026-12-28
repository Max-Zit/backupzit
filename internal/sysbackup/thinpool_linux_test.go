package sysbackup

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
)

func TestParseThin(t *testing.T) {
	pools, n := parseThin("  data|thin-pool|3221225472|4194304|65536\n  root|linear|5368709120||0\n  swap|linear|536870912||0\n  vm-101-disk-0|thin|2147483648||0\n  vm-102-disk-0|thin|1||0\n\n")
	if len(pools) != 1 || pools[0] != (thinPool{"data", "3221225472", "4194304", "65536"}) || n != 2 {
		t.Errorf("%+v, %d volumes", pools, n)
	}
	if pools, n := parseThin("  root|linear|1||0\n"); len(pools) != 0 || n != 0 {
		t.Errorf("without a pool: %+v %d", pools, n)
	}
}

// Nothing an earlier system wrote may be left where a partition begins or ends;
// what lies between the partitions is not touched.
func TestClearStarts(t *testing.T) {
	const s = 512
	img := filepath.Join(t.TempDir(), "disk")
	if err := os.WriteFile(img, bytes.Repeat([]byte{0xAA}, 8<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	j := &restoreJob{dev: img, sector: s,
		parts: map[int]repo.SystemPartition{1: {Number: 1, Start: 34 * s}, 2: {Number: 2, Start: 2048 * s}},
		sizes: map[int]uint64{1: 2014 * s, 2: 4 << 20}}
	if err := j.clearStarts(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(img)
	if err != nil {
		t.Fatal(err)
	}
	for at, want := range map[int]byte{0: 0xAA, 34*s - 1: 0xAA, 34 * s: 0, 2047 * s: 0, 2048 * s: 0, 2<<20 - 1: 0, 2 << 20: 0xAA, 4 << 20: 0, 5<<20 - 1: 0, 5 << 20: 0xAA} {
		if b[at] != want {
			t.Errorf("byte %d is %x, want %x", at, b[at], want)
		}
	}
	if len(b) != 8<<20 {
		t.Errorf("%d bytes", len(b))
	}
}
