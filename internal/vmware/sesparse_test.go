package vmware

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math/rand"
	"strings"
	"testing"
)

// makeSESparse builds an extent of a disk with the grains of data, stored in
// a mixed order; grains missing in data are absent, unmapped or zeroed.
func makeSESparse(size int, data map[int][]byte) []byte {
	const grain, per = 4096, 4096
	put := func(b []byte, i int, v uint64) { binary.LittleEndian.PutUint64(b[8*i:], v) }
	grains := size / grain
	tables := (grains + per - 1) / per
	const mib = 1 << 20
	f := make([]byte, 6*mib+(len(data)+5000)*grain)
	for i, v := range map[int]uint64{0: seMagic, 1: seVersion, 2: uint64(size / 512), 3: 8, 4: 64, 6: 0x200, 10: 1, 11: 1, 12: 2, 13: 2, 14: 0x800, 15: 0x800,
		16: 0x1000, 17: 0x800, 18: 0x1800, 19: 0x800, 20: 0x2000, 21: 0x800, 22: 0x2800, 23: 0x800, 24: 0x3000, 25: uint64((len(data) + 5000) * 8)} {
		put(f, i, v)
	}
	put(f[512:], 0, seStateMagic)
	order := rand.New(rand.NewSource(4)).Perm(len(data) + 5000)
	n := 0
	for t := 0; t < tables; t++ {
		used := false
		tab := f[3*mib+t*per*8:]
		for g := t * per; g < min((t+1)*per, grains); g++ {
			d, ok := data[g]
			switch {
			case ok:
				k := order[n]
				n++
				copy(f[6*mib+k*grain:], d)
				put(tab, g-t*per, seData<<60|uint64(k&0xfff)<<48|uint64(k>>12))
				used = true
			case g%97 == 1:
				put(tab, g-t*per, seZero<<60)
				used = true
			case g%97 == 2:
				put(tab, g-t*per, seUnmapped<<60)
				used = true
			}
		}
		if used {
			put(f[2*mib:], t, seDirUsed<<32|uint64(t))
		}
	}
	return f
}

// #200: the copy vCenter makes of a quiesced snapshot's disk.
func TestSESparse(t *testing.T) {
	const size = 40 << 20 // three tables, the last not full
	want := make([]byte, size)
	rnd := rand.New(rand.NewSource(5))
	data := map[int][]byte{}
	for g := 0; g < size/4096; g++ {
		if g < 4096 && g%3 == 0 || g > 9000 && g < 10100 || g == size/4096-1 {
			b := make([]byte, 4096)
			rnd.Read(b)
			data[g] = b
			copy(want[g*4096:], b)
		}
	}
	f := makeSESparse(size, data)
	s, err := openSESparse(bytes.NewReader(f), size/512)
	if err != nil {
		t.Fatal(err)
	}
	got := bytes.Repeat([]byte{0xee}, size)
	if n, err := s.ReadAt(got, 0); n != size || err != nil || !bytes.Equal(got, want) {
		t.Fatalf("whole disk: %d %v, equal %v", n, err, bytes.Equal(got, want))
	}
	for range 300 {
		off := rnd.Intn(size)
		b := bytes.Repeat([]byte{0xee}, 1+rnd.Intn(300000))
		n, err := s.ReadAt(b, int64(off))
		end := min(off+len(b), size)
		if n != end-off || (err == io.EOF) != (off+len(b) > size) || err != nil && err != io.EOF || !bytes.Equal(b[:n], want[off:end]) {
			t.Fatalf("at %d, %d bytes: %d %v", off, len(b), n, err)
		}
	}
	if _, err := s.ReadAt(got[:1], size); err != io.EOF {
		t.Errorf("past the end: %v", err)
	}
}

// What is not understood is an error, never zeros in a backup.
func TestSESparseRefused(t *testing.T) {
	const size = 32 << 20
	good := func() []byte { return makeSESparse(size, map[int][]byte{5: bytes.Repeat([]byte{7}, 4096)}) }
	word := func(at int, v uint64) func([]byte) []byte {
		return func(f []byte) []byte { binary.LittleEndian.PutUint64(f[at:], v); return f }
	}
	entry := 3<<20 + 5*8
	for name, change := range map[string]func([]byte) []byte{
		"no header": word(0, 1), "version": word(8, 0x300000000), "capacity": word(16, 99), "grain size": word(24, 16), "table size": word(32, 128), "flags": word(40, 1),
		"no state": word(512, 0), "journal": word(512+24, 1), "directory outside": word(128, 1<<50), "directory small": word(136, 0), "directory entry": word(2<<20, 1<<40),
		"table outside": word(2<<20, seDirUsed<<32|500), "entry type": word(entry, 7<<60), "absent with a value": word(entry, 12), "grain outside": word(entry, seData<<60|0xffff),
		"cut off": func(f []byte) []byte { return f[:6<<20] }, "short": func(f []byte) []byte { return f[:700] }, "empty": func([]byte) []byte { return nil },
	} {
		s, err := openSESparse(bytes.NewReader(change(good())), size/512)
		if err == nil {
			_, err = s.ReadAt(make([]byte, size), 0)
		}
		if err == nil || errors.Is(err, io.EOF) || !strings.Contains(err.Error(), "SEsparse") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func FuzzSESparse(f *testing.F) {
	g := makeSESparse(16<<20, map[int][]byte{0: make([]byte, 4096)})[:4<<20]
	f.Add(g[:1024], g[2<<20:2<<20+64], g[3<<20:3<<20+64])
	f.Fuzz(func(_ *testing.T, head, dir, tab []byte) {
		b := append([]byte(nil), g...)
		copy(b[:1024], head)
		copy(b[2<<20:2<<20+4096], dir)
		copy(b[3<<20:3<<20+32768], tab)
		if s, err := openSESparse(bytes.NewReader(b), 16<<20/512); err == nil {
			_, _ = s.ReadAt(make([]byte, 1<<20), 1<<19)
		}
	})
}
