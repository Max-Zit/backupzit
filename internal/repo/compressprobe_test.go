package repo

import (
	"bytes"
	"context"
	"math/rand/v2"
	"testing"
)

func randomData(n int, seed uint64) []byte {
	rng := rand.New(rand.NewPCG(seed, seed))
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(rng.Uint32())
	}
	return b
}

func TestLooksIncompressible(t *testing.T) {
	text := bytes.Repeat([]byte("the quick brown fox jumps over the lazy dog. "), 40000)
	for _, c := range []struct {
		name string
		data []byte
		want bool
	}{
		{"random 1 MiB", randomData(1<<20, 1), true},
		{"random 64 KiB", randomData(64<<10, 2), true},
		{"random below the minimum", randomData(32<<10, 3), false},
		{"text", text, false},
		{"zeros", make([]byte, 1<<20), false},
		{"half text, half random at the end", append(append([]byte(nil), text[:1<<19]...), randomData(1<<19, 4)...), false},
	} {
		if got := looksIncompressible(c.data); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// Incompressible and compressible blobs both come back unchanged, whether
// they were saved one by one or by the writer, and both ways store the same.
func TestIncompressibleBlobsRoundTrip(t *testing.T) {
	blobs := [][]byte{randomData(1<<20, 5), bytes.Repeat([]byte("abc"), 200000), randomData(300<<10, 6), make([]byte, 100<<10)}
	var packs [2]map[string][]byte
	for i, workers := range []int{1, 4} {
		be := newMemBackend()
		r := newTestRepo(t, be, 4<<20)
		res := saveAll(t, r, workers, blobs)
		for j, b := range blobs {
			got, err := r.LoadBlob(context.Background(), DataBlob, res[j].id)
			if err != nil || !bytes.Equal(got, b) {
				t.Fatalf("workers=%d blob %d: %v", workers, j, err)
			}
		}
		packs[i] = map[string][]byte{}
		for n, d := range be.objs {
			if len(n) > 5 && n[:5] == "data/" {
				packs[i][n] = d
			}
		}
	}
	if len(packs[0]) == 0 || len(packs[0]) != len(packs[1]) {
		t.Fatalf("%d and %d packs", len(packs[0]), len(packs[1]))
	}
	for n, d := range packs[0] {
		if !bytes.Equal(d, packs[1][n]) {
			t.Errorf("pack %s differs between SaveBlob and the writer", n)
		}
	}
}

func benchmarkSave(b *testing.B, data []byte) {
	b.SetBytes(int64(len(data)))
	ctx := context.Background()
	for i := 0; i < b.N; i++ {
		r := newTestRepo(b, newMemBackend(), 16<<20)
		// A different blob each round so it is never a duplicate.
		d := append([]byte(nil), data...)
		d[0], d[1] = byte(i), byte(i>>8)
		if _, _, err := r.SaveBlob(ctx, DataBlob, d); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSaveBlobRandom(b *testing.B) { benchmarkSave(b, randomData(1<<20, 7)) }
func BenchmarkSaveBlobText(b *testing.B) {
	benchmarkSave(b, bytes.Repeat([]byte("the quick brown fox jumps over the lazy dog. "), 24000))
}
