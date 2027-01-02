package pgsql

import (
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
)

// The number of WAL segments per log number depends on the segment size: with
// 16 MiB taken for granted, a cluster made with initdb --wal-segsize=64 looked as
// if WAL was missing at each fourth of a log, and point-in-time restores ended
// there.
func TestNextSegment(t *testing.T) {
	const mib = 1 << 20
	for _, c := range []struct {
		seg  string
		size int64
		want string
	}{
		{"000000010000000A000000FE", 16 * mib, "000000010000000A000000FF"},
		{"000000010000000A000000FF", 16 * mib, "000000010000000B00000000"},
		{"000000010000000A0000003F", 64 * mib, "000000010000000B00000000"},
		{"000000010000000A0000003E", 64 * mib, "000000010000000A0000003F"},
		{"000000010000000A00000003", 1024 * mib, "000000010000000B00000000"},
		{"000000010000000A000000FF", mib, "000000010000000A00000100"},
		{"000000010000000A00000FFF", mib, "000000010000000B00000000"},
		{"not a segment", 16 * mib, ""},
	} {
		if got := NextSegment(c.seg, c.size); got != c.want {
			t.Errorf("NextSegment(%s, %d MiB) = %s, want %s", c.seg, c.size/mib, got, c.want)
		}
	}
}

// Backups before 0.89 did not record the segment size: it follows from the
// size of the stored files.
func TestSegmentBytes(t *testing.T) {
	const mib = 1 << 20
	for _, c := range []struct {
		first, last string
		size        uint64
		recorded    int64
		want        int64
	}{
		{"000000010000000A00000001", "000000010000000A00000001", 16 * mib, 0, 16 * mib},
		{"000000010000000A00000001", "000000010000000A00000004", 64 * mib, 0, 16 * mib},
		{"000000010000000A00000001", "000000010000000A00000004", 64*mib + 41, 0, 16 * mib}, // and a .history file
		{"000000010000000A00000001", "000000010000000A00000001", 64 * mib, 0, 64 * mib},
		{"000000010000000A0000003F", "000000010000000B00000000", 128 * mib, 0, 64 * mib},
		{"000000010000000A000000FF", "000000010000000B00000000", 32 * mib, 0, 16 * mib},
		{"000000010000000A00000001", "000000010000000A00000008", 8 * mib, 0, mib},
		{"000000010000000A00000050", "000000010000000B0000004F", 4096 * mib, 0, 16 * mib}, // would fit 1 GiB, which has no segment 50
		{"000000010000000A00000001", "000000010000000A00000009", 48 * mib, 0, 16 * mib},   // segments missing in between: not known
		{"000000010000000A00000001", "000000010000000A00000001", 16 * mib, 64 * mib, 64 * mib},
		{"x", "y", 1, 0, 16 * mib},
	} {
		if got := SegmentBytes(&repo.SQLDatabase{FirstLSN: c.first, LastLSN: c.last, Size: c.size, SegmentBytes: c.recorded}); got != c.want {
			t.Errorf("SegmentBytes(%s-%s, %d) = %d MiB, want %d MiB", c.first, c.last, c.size, got/mib, c.want/mib)
		}
	}
}
