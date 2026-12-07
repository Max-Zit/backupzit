package repo

import (
	"encoding/binary"
	"testing"
)

// benchPacks builds an index of packs × blobsPer blobs (a repository of
// about packs × 16 MiB: 8 000 packs are 128 GiB, 2 million blobs).
func benchPacks(packs, blobsPer int) []indexPack {
	out := make([]indexPack, packs)
	var n uint64
	for i := range out {
		binary.LittleEndian.PutUint64(out[i].ID[:], uint64(i)+1)
		out[i].Blobs = make([]PackedBlob, blobsPer)
		for j := range out[i].Blobs {
			n++
			b := &out[i].Blobs[j]
			b.Type = DataBlob
			binary.LittleEndian.PutUint64(b.ID[:], n*2654435761)
			b.Offset, b.Length, b.Raw = uint32(j*4096), 4096, 8192
		}
	}
	return out
}

// Loading the index of a repository into memory: done once per backup, restore
// and check.
func BenchmarkIndexLoad(b *testing.B) {
	packs := benchPacks(2000, 250) // 500 000 blobs
	raw, err := encodeIndexFile(packs)
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		f, err := decodeIndexFile(raw)
		if err != nil {
			b.Fatal(err)
		}
		x := newIndex()
		for _, p := range f.Packs {
			x.addPack(p.ID, p.Blobs)
		}
		if x.Len() != 500000 {
			b.Fatalf("%d blobs", x.Len())
		}
	}
}

// One lookup per chunk of every file the backup reads or restores.
func BenchmarkIndexLookup(b *testing.B) {
	packs := benchPacks(2000, 250)
	x := newIndex()
	for _, p := range packs {
		x.addPack(p.ID, p.Blobs)
	}
	handles := make([]BlobHandle, 0, 1<<16)
	for i := 0; len(handles) < cap(handles); i += 7 {
		p := packs[i%len(packs)]
		bl := p.Blobs[(i/len(packs))%len(p.Blobs)]
		handles = append(handles, BlobHandle{Type: bl.Type, ID: bl.ID})
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, ok := x.Lookup(handles[i%len(handles)]); !ok {
			b.Fatal("blob not found")
		}
	}
}
