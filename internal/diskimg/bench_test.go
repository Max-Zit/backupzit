package diskimg

import (
	"context"
	"encoding/binary"
	"math/rand/v2"
	"testing"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// synthDisk is a virtual disk made on the fly: per MiB, a quarter is zeros
// (unallocated space), a quarter random (compressed files), a quarter text
// (compressible) and a quarter random again. Every non-zero MiB is different,
// so nothing deduplicates. Reading costs a copy, not random numbers.
type synthDisk struct {
	size   int64
	random []byte
	text   []byte
}

func newSynthDisk(size int64) *synthDisk {
	d := &synthDisk{size: size, random: make([]byte, BlockSize), text: make([]byte, BlockSize)}
	rng := rand.New(rand.NewPCG(5, 6))
	for i := range d.random {
		d.random[i] = byte(rng.Uint32())
	}
	words := []string{"backup ", "restore ", "virtual ", "machine ", "checkpoint ", "disk ", "block ", "pack "}
	for i := 0; i < len(d.text); {
		i += copy(d.text[i:], words[rng.IntN(len(words))])
	}
	return d
}

func (d *synthDisk) ReadAt(p []byte, off int64) (int, error) {
	n := 0
	for n < len(p) && off+int64(n) < d.size {
		pos := off + int64(n)
		mib := pos / BlockSize
		in := int(pos % BlockSize)
		var src []byte
		switch mib % 4 {
		case 0:
			// zeros
		case 1, 3:
			src = d.random
		case 2:
			src = d.text
		}
		c := min(len(p)-n, BlockSize-in, int(d.size-pos))
		if src == nil {
			clear(p[n : n+c])
		} else {
			copy(p[n:n+c], src[in:in+c])
			if in < 8 && c >= 8 { // make the MiB unique
				binary.LittleEndian.PutUint64(p[n:], uint64(mib))
			}
		}
		n += c
	}
	return n, nil
}

// BenchmarkStoreAreas is a full backup of a 512 MiB disk (the path of a
// Hyper-V or image backup after the data is read): MB/s of disk size.
func BenchmarkStoreAreas(b *testing.B) {
	const size = 512 << 20
	disk := newSynthDisk(size)
	b.SetBytes(size)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		be, err := backend.OpenLocal(b.TempDir())
		if err != nil {
			b.Fatal(err)
		}
		r, err := repo.Init(context.Background(), be)
		if err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
		if _, err := Store(context.Background(), r, disk, size, 0, "bench", "bench", nil); err != nil {
			b.Fatal(err)
		}
		if err := r.Flush(context.Background()); err != nil {
			b.Fatal(err)
		}
	}
}
