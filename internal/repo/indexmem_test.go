package repo

import (
	"runtime"
	"testing"
)

// A repository of a few million blobs keeps the index in memory for every
// backup, restore and check. An entry took 185 bytes (the pack's 32-byte ID
// in every location); with a pack number it takes about 118. The limit has
// room for another Go version's map, not for the ID in every entry again.
func TestIndexMemoryPerBlob(t *testing.T) {
	packs := benchPacks(2000, 250) // 500 000 blobs
	var m0, m1 runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m0)
	x := newIndex()
	for _, p := range packs {
		x.addPack(p.ID, p.Blobs)
	}
	runtime.GC()
	runtime.ReadMemStats(&m1)
	per := float64(m1.HeapAlloc-m0.HeapAlloc) / float64(x.Len())
	t.Logf("%d blobs, %.0f bytes per blob", x.Len(), per)
	if per > 150 {
		t.Errorf("%.0f bytes per blob in the index: the locations grew again", per)
	}
	if loc, ok := x.Lookup(BlobHandle{Type: packs[7].Blobs[3].Type, ID: packs[7].Blobs[3].ID}); !ok || loc.Pack != packs[7].ID || loc.Offset != 3*4096 {
		t.Errorf("lookup after compacting: %+v %v", loc, ok)
	}
	runtime.KeepAlive(packs)
	runtime.KeepAlive(x)
}
