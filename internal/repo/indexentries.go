package repo

import (
	"context"
	"errors"
	"fmt"

	"github.com/max-zit/backupzit/internal/backend"
)

// indexEntries lists every pack with all its blobs as the index files
// names record them on the storage. The in-memory index keeps one location
// per blob ("first one wins"), so a blob two packs hold (two backups that
// stored the same new data at the same time) is mapped to only one of
// them: a repair that rewrote the index from memory would drop the other,
// intact copy for good (0.70 review R2). Packs the in-memory index lists
// that no readable file records (recovered from their headers) are added
// from memory. A damaged file is skipped when skipDamaged is set.
func (r *Repository) indexEntries(ctx context.Context, names []string, skipDamaged bool) (map[ID][]PackedBlob, error) {
	out := map[ID][]PackedBlob{}
	seen := map[ID]map[BlobHandle]bool{}
	add := func(p ID, b PackedBlob) {
		h := BlobHandle{Type: b.Type, ID: b.ID}
		if seen[p] == nil {
			seen[p] = map[BlobHandle]bool{}
		}
		if seen[p][h] {
			return
		}
		seen[p][h] = true
		out[p] = append(out[p], b)
	}
	for _, n := range names {
		sealed, err := backend.LoadMax(ctx, r.be, n, maxIndexSize)
		if skipDamaged && errors.Is(err, backend.ErrTooLarge) {
			continue // damaged like a file that does not parse (0.71 S3)
		}
		if err != nil {
			return nil, fmt.Errorf("load %s: %w", n, err)
		}
		f, err := r.parseIndexFile(n, sealed)
		if err != nil {
			if skipDamaged && errors.Is(err, errIndexDamaged) {
				continue
			}
			return nil, err
		}
		for _, p := range f.Packs {
			for _, b := range p.Blobs {
				add(p.ID, b)
			}
		}
	}
	fromFiles := map[ID]bool{}
	for p := range out {
		fromFiles[p] = true
	}
	r.idx.Each(func(h BlobHandle, l Location) {
		if !fromFiles[l.Pack] {
			add(l.Pack, PackedBlob{Type: h.Type, ID: h.ID, Offset: l.Offset, Length: l.Length, Raw: l.Raw})
		}
	})
	return out, nil
}

// lostWithout lists the blobs of the dropped packs that no other pack in
// entries holds.
func lostWithout(entries map[ID][]PackedBlob, drop map[ID]bool) map[BlobHandle]bool {
	elsewhere := map[BlobHandle]bool{}
	for p, blobs := range entries {
		if drop[p] {
			continue
		}
		for _, b := range blobs {
			elsewhere[BlobHandle{Type: b.Type, ID: b.ID}] = true
		}
	}
	lost := map[BlobHandle]bool{}
	for p := range drop {
		for _, b := range entries[p] {
			if h := (BlobHandle{Type: b.Type, ID: b.ID}); !elsewhere[h] {
				lost[h] = true
			}
		}
	}
	return lost
}
