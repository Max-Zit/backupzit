package imaging

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

// mediaErr is a read error of a bad sector on this system, wrapped as
// os.File.ReadAt returns it.
var mediaErr error = &os.PathError{Op: "read", Path: `\\.\PhysicalDrive0`, Err: mediaErrnos[0]}

// badDisk is a reader whose bytes are 0xAB, with regions that cannot be
// read: a request that touches one fails with err (mediaErr when nil),
// or reads short up to it when short is set.
type badDisk struct {
	size   int64
	broken [][2]int64 // [from, to) in bytes
	err    error
	short  bool
	reads  int
}

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { return c.t }

func (d *badDisk) ReadAt(p []byte, off int64) (int, error) {
	d.reads++
	end := off + int64(len(p))
	if off < 0 || end > d.size {
		return 0, io.EOF
	}
	err := d.err
	if err == nil {
		err = mediaErr
	}
	for _, b := range d.broken {
		if off < b[1] && end > b[0] {
			n := 0
			if d.short && off < b[0] {
				n = int(b[0] - off)
				for i := 0; i < n; i++ {
					p[i] = 0xAB
				}
			}
			return n, err
		}
	}
	for i := range p {
		p[i] = 0xAB
	}
	return len(p), nil
}

func checkBytes(t *testing.T, buf []byte, from, to int, want byte) {
	t.Helper()
	for i := from; i < to; i++ {
		if buf[i] != want {
			t.Fatalf("byte %d = %#x, want %#x", i, buf[i], want)
		}
	}
}

func TestAHealthyBlockIsReadWhole(t *testing.T) {
	buf := make([]byte, 8192)
	var pi repo.PartitionImage
	disk := &badDisk{size: 1 << 20}
	if err := newBadReads(4096).read(disk, buf, 0, &pi); err != nil {
		t.Fatal(err)
	}
	if pi.UnreadableBytes != 0 || disk.reads != 1 {
		t.Fatalf("unreadable = %d, reads = %d", pi.UnreadableBytes, disk.reads)
	}
	checkBytes(t, buf, 0, len(buf), 0xAB)
}

// Only media errors are stored as zeros; every other error still fails
// the backup, as before.
func TestOnlyMediaErrorsAreTolerated(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		ok   bool
	}{
		{"media error", mediaErr, true},
		{"bare media errno", mediaErrnos[len(mediaErrnos)-1], true},
		{"access denied", &os.PathError{Op: "read", Path: "x", Err: accessDenied()}, false},
		{"other errno", syscall.Errno(87), false},
		{"end of file", io.EOF, false},
		{"unexpected EOF", io.ErrUnexpectedEOF, false},
		{"plain error", errors.New("device gone"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf := make([]byte, 8192)
			var pi repo.PartitionImage
			disk := &badDisk{size: 1 << 20, broken: [][2]int64{{4096, 8192}}, err: tc.err}
			err := newBadReads(4096).read(disk, buf, 0, &pi)
			if tc.ok {
				if err != nil {
					t.Fatal(err)
				}
				if pi.UnreadableBytes != 4096 {
					t.Fatalf("unreadable = %d", pi.UnreadableBytes)
				}
				return
			}
			if err == nil {
				t.Fatal("no error")
			}
			if pi.UnreadableBytes != 0 {
				t.Fatalf("unreadable = %d after a non-media error", pi.UnreadableBytes)
			}
		})
	}
}

// Windows' media errors: CRC, sector not found, read fault, I/O device.
func TestMediaErrnos(t *testing.T) {
	for _, e := range mediaErrnos {
		if !isMediaError(&os.PathError{Op: "read", Err: e}) {
			t.Errorf("%d not a media error", e)
		}
	}
	if isMediaError(nil) || isMediaError(accessDenied()) {
		t.Fatal("access denied counted as a media error")
	}
}

// A bad sector no longer fails the whole block: it is zeroed, the rest of
// the block is intact and the place is recorded.
func TestABadSectorIsZeroedAndTheRestIsKept(t *testing.T) {
	buf := make([]byte, 16384)
	var pi repo.PartitionImage
	disk := &badDisk{size: 1 << 20, broken: [][2]int64{{4096, 8192}}}
	if err := newBadReads(4096).read(disk, buf, 1<<16, &pi); err != nil {
		t.Fatal(err)
	}
	checkBytes(t, buf, 0, 16384, 0xAB) // the bad place is not in this block
	if err := newBadReads(4096).read(disk, buf, 0, &pi); err != nil {
		t.Fatal(err)
	}
	checkBytes(t, buf, 0, 4096, 0xAB)
	checkBytes(t, buf, 4096, 8192, 0)
	checkBytes(t, buf, 8192, 16384, 0xAB)
	want := []repo.ByteRange{{Offset: 4096, Length: 4096}}
	if pi.UnreadableBytes != 4096 || pi.UnreadableCount != 1 || len(pi.UnreadableRanges) != 1 || pi.UnreadableRanges[0] != want[0] {
		t.Fatalf("recorded %d bytes, %d places %v", pi.UnreadableBytes, pi.UnreadableCount, pi.UnreadableRanges)
	}
}

// The retry uses the disk's sector size: a 512 byte bad sector costs 512
// bytes, not 4 KiB; a size that does not divide a block falls back.
func TestTheRetryUsesTheSectorSize(t *testing.T) {
	buf := make([]byte, 8192)
	var pi repo.PartitionImage
	disk := &badDisk{size: 1 << 20, broken: [][2]int64{{1024, 1536}}}
	if err := newBadReads(512).read(disk, buf, 0, &pi); err != nil {
		t.Fatal(err)
	}
	checkBytes(t, buf, 1024, 1536, 0)
	checkBytes(t, buf, 1536, 8192, 0xAB)
	if pi.UnreadableBytes != 512 {
		t.Fatalf("unreadable = %d, want 512", pi.UnreadableBytes)
	}
	for _, s := range []uint32{0, 100, 3000, 2 * BlockSize} {
		if b := newBadReads(s); b.sector != sectorRetry {
			t.Errorf("sector size %d: retry piece %d", s, b.sector)
		}
	}
}

// Half a sector readable: the half that was read stays, the other half is zero.
func TestAPartlyReadSectorKeepsWhatWasRead(t *testing.T) {
	buf := make([]byte, 4096)
	var pi repo.PartitionImage
	disk := &badDisk{size: 1 << 20, broken: [][2]int64{{2048, 4096}}, short: true}
	if err := newBadReads(4096).read(disk, buf, 0, &pi); err != nil {
		t.Fatal(err)
	}
	if pi.UnreadableBytes != 2048 || pi.UnreadableRanges[0].Offset != 2048 {
		t.Fatalf("unreadable = %d at %v, want 2048 at 2048", pi.UnreadableBytes, pi.UnreadableRanges)
	}
	checkBytes(t, buf, 0, 2048, 0xAB)
	checkBytes(t, buf, 2048, 4096, 0)
}

// After failedSectorsPerBlock failed sectors the rest of the block is not
// tried: it is zeroed and counted, with one read per failed sector only.
func TestABadAreaZeroesTheRestOfTheBlock(t *testing.T) {
	buf := make([]byte, BlockSize)
	var pi repo.PartitionImage
	// Sectors 2..9 fail, everything after them would read.
	disk := &badDisk{size: 4 << 20, broken: [][2]int64{{2 * 4096, 10 * 4096}}}
	if err := newBadReads(4096).read(disk, buf, 0, &pi); err != nil {
		t.Fatal(err)
	}
	checkBytes(t, buf, 0, 2*4096, 0xAB)
	checkBytes(t, buf, 2*4096, BlockSize, 0)
	if want := uint64(BlockSize - 2*4096); pi.UnreadableBytes != want {
		t.Fatalf("unreadable = %d, want %d", pi.UnreadableBytes, want)
	}
	if pi.UnreadableCount != 1 || len(pi.UnreadableRanges) != 1 {
		t.Fatalf("places %d %v, want one merged range", pi.UnreadableCount, pi.UnreadableRanges)
	}
	// 1 whole-block read + 2 good + 8 failed sectors.
	if disk.reads != 1+2+failedSectorsPerBlock {
		t.Fatalf("reads = %d", disk.reads)
	}
}

// The list of places is capped, the count and bytes are not.
func TestTheRangeListIsCapped(t *testing.T) {
	var broken [][2]int64
	for i := int64(0); i < 2*repo.MaxUnreadableRanges; i++ {
		broken = append(broken, [2]int64{i * BlockSize, i*BlockSize + 512})
	}
	disk := &badDisk{size: 3 * repo.MaxUnreadableRanges * BlockSize, broken: broken}
	b := newBadReads(512)
	var pi repo.PartitionImage
	buf := make([]byte, BlockSize)
	for i := int64(0); i < 2*repo.MaxUnreadableRanges; i++ {
		if err := b.read(disk, buf, i*BlockSize, &pi); err != nil {
			t.Fatal(err)
		}
	}
	if len(pi.UnreadableRanges) != repo.MaxUnreadableRanges || pi.UnreadableCount != 2*repo.MaxUnreadableRanges || pi.UnreadableBytes != 2*repo.MaxUnreadableRanges*512 {
		t.Fatalf("%d ranges, count %d, %d bytes", len(pi.UnreadableRanges), pi.UnreadableCount, pi.UnreadableBytes)
	}
}

// Too much damage: the backup stops instead of spending hours on a dying
// disk, by bytes, by failed reads or by time, counted over all partitions.
func TestADyingDiskStopsTheBackup(t *testing.T) {
	t.Run("bytes", func(t *testing.T) {
		disk := &badDisk{size: 256 << 20, broken: [][2]int64{{0, 256 << 20}}}
		b := newBadReads(4096)
		var err error
		for off := int64(0); off < disk.size && err == nil; off += BlockSize {
			var pi repo.PartitionImage // a new partition each time: the limit is per backup
			err = b.read(disk, make([]byte, BlockSize), off, &pi)
		}
		if err == nil || !strings.Contains(err.Error(), "the backup stops") {
			t.Fatalf("error = %v", err)
		}
		if b.bytes <= UnreadableLimit || b.bytes > UnreadableLimit+BlockSize {
			t.Fatalf("stopped at %d bytes, limit is %d", b.bytes, UnreadableLimit)
		}
	})
	t.Run("failed reads", func(t *testing.T) {
		// One bad 512 byte sector per block: few bytes, many reads.
		var broken [][2]int64
		for i := int64(0); i < maxFailedReads+10; i++ {
			broken = append(broken, [2]int64{i * 8192, i*8192 + 512})
		}
		disk := &badDisk{size: (maxFailedReads + 20) * 8192, broken: broken}
		b := newBadReads(512)
		var pi repo.PartitionImage
		var err error
		for off := int64(0); off < disk.size && err == nil; off += 8192 {
			err = b.read(disk, make([]byte, 8192), off, &pi)
		}
		if err == nil || b.failed != maxFailedReads+1 {
			t.Fatalf("error = %v after %d failed reads", err, b.failed)
		}
	})
	t.Run("time", func(t *testing.T) {
		clock := &fakeClock{t: time.Unix(0, 0)}
		disk := &badDisk{size: 1 << 30, broken: [][2]int64{{0, 1 << 30}}}
		b := newBadReads(4096)
		b.now = clock.now
		var pi repo.PartitionImage
		var err error
		blocks := 0
		for off := int64(0); off < disk.size && err == nil; off += BlockSize {
			// Each failed read takes the drive a minute.
			slow := &slowDisk{badDisk: disk, clock: clock, per: time.Minute}
			err = b.read(slow, make([]byte, BlockSize), off, &pi)
			blocks++
		}
		if err == nil || !strings.Contains(err.Error(), "spent on them") || b.spent > maxBadReadTime+10*time.Minute {
			t.Fatalf("error = %v after %v, %d blocks", err, b.spent, blocks)
		}
		if b.bytes > UnreadableLimit || b.failed > maxFailedReads {
			t.Fatalf("stopped by another limit: %d bytes, %d reads", b.bytes, b.failed)
		}
	})
}

// slowDisk is a badDisk whose failed reads take per on the clock.
type slowDisk struct {
	*badDisk
	clock *fakeClock
	per   time.Duration
}

func (d *slowDisk) ReadAt(p []byte, off int64) (int, error) {
	n, err := d.badDisk.ReadAt(p, off)
	if err != nil {
		d.clock.t = d.clock.t.Add(d.per)
	}
	return n, err
}

// The image metadata keeps the places, and old snapshots without them read
// as undamaged: the fields are additive.
func TestUnreadableMetadataRoundTrip(t *testing.T) {
	pi := repo.PartitionImage{Number: 2, Included: true}
	b := newBadReads(4096)
	disk := &badDisk{size: 1 << 20, broken: [][2]int64{{4096, 8192}}}
	if err := b.read(disk, make([]byte, 16384), 0, &pi); err != nil {
		t.Fatal(err)
	}
	sn := repo.Snapshot{Images: []repo.DiskImage{{Partitions: []repo.PartitionImage{pi, {Number: 3}}}}}
	raw, err := json.Marshal(sn)
	if err != nil {
		t.Fatal(err)
	}
	var back repo.Snapshot
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.UnreadableBytes() != 4096 || back.Images[0].Partitions[0].UnreadableRanges[0] != (repo.ByteRange{Offset: 4096, Length: 4096}) {
		t.Fatalf("round trip: %s", raw)
	}
	var old repo.Snapshot
	if err := json.Unmarshal([]byte(`{"images":[{"number":0,"size":1,"sector_size":512,"style":"gpt","head":"`+strings.Repeat("0", 64)+`","partitions":[{"number":1,"offset":0,"length":1,"included":true}]}]}`), &old); err != nil {
		t.Fatal(err)
	}
	if old.UnreadableBytes() != 0 {
		t.Fatal("an old snapshot reads as damaged")
	}
	if strings.Contains(string(mustJSON(t, repo.PartitionImage{Number: 1})), "unreadable") {
		t.Fatal("an undamaged partition writes unreadable fields")
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestUnreadableErrorNamesTheSize(t *testing.T) {
	for _, tc := range []struct {
		pi   repo.PartitionImage
		want string
	}{
		{repo.PartitionImage{UnreadableBytes: 512, UnreadableCount: 1}, "512 B unreadable in 1 place"},
		{repo.PartitionImage{UnreadableBytes: 8 << 10, UnreadableCount: 2}, "8.0 KiB unreadable in 2 places"},
		{repo.PartitionImage{UnreadableBytes: 3 << 20, UnreadableCount: 40}, "3.0 MiB unreadable in 40 places"},
	} {
		if s := unreadableError(&tc.pi).Error(); !strings.Contains(s, tc.want) {
			t.Errorf("%s, want %q", s, tc.want)
		}
	}
}

// accessDenied is the system's access-denied error: 5 on Windows, while 5
// is EIO (a media error) elsewhere.
func accessDenied() syscall.Errno {
	if runtime.GOOS == "windows" {
		return syscall.Errno(5)
	}
	return syscall.EACCES
}
