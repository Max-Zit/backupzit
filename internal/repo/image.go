package repo

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
)

// MapBlob holds a block map of a partition image: one 32 byte blob ID per
// block, where the null ID means "not stored" (unused file system space).
const MapBlob BlobType = 3

// mapEntriesPerBlob bounds map blob size to 256 KiB.
const mapEntriesPerBlob = 8192

// DiskImage records the layout of a backed up disk and its partition images.
type DiskImage struct {
	Number int    `json:"number"`
	Model  string `json:"model,omitempty"`
	// Serial: the disk's serial number (agents 0.66 and newer), so that an
	// image job can name its disk by it (#113).
	Serial       string `json:"serial,omitempty"`
	Size         uint64 `json:"size"`
	SectorSize   uint32 `json:"sector_size"`
	Style        string `json:"style"` // "gpt" | "mbr"
	GPTDiskID    string `json:"gpt_disk_id,omitempty"`
	MBRSignature uint32 `json:"mbr_signature,omitempty"`
	// Head is a data blob with the first MiB of the disk (MBR boot code,
	// GPT header and entries), used to restore boot code on MBR disks.
	Head ID `json:"head"`
	// HeadTail: so many bytes at the end of Head are the end of the disk, not
	// its start: the description of the volumes of a dynamic MBR disk (#210).
	HeadTail   uint32           `json:"head_tail,omitempty"`
	Partitions []PartitionImage `json:"partitions"`
}

// PartitionImage records one partition and, if included, its contents.
type PartitionImage struct {
	Number        int      `json:"number"`
	Offset        uint64   `json:"offset"`
	Length        uint64   `json:"length"`
	GPTType       string   `json:"gpt_type,omitempty"`
	GPTID         string   `json:"gpt_id,omitempty"`
	GPTAttributes uint64   `json:"gpt_attributes,omitempty"`
	Name          string   `json:"name,omitempty"`
	MBRType       uint8    `json:"mbr_type,omitempty"`
	Bootable      bool     `json:"bootable,omitempty"`
	MountPoints   []string `json:"mount_points,omitempty"`
	FileSystem    string   `json:"file_system,omitempty"`
	Label         string   `json:"label,omitempty"`

	// Included is false for partitions that are part of the layout but
	// whose contents were not backed up.
	Included bool `json:"included"`
	// Method is "used-blocks" (only allocated file system clusters) or "full".
	Method string `json:"method,omitempty"`
	// Source is "vss" when read from a shadow copy, otherwise "live".
	Source string `json:"source,omitempty"`
	// BitLocker tells whether a partition read through a shadow copy was a
	// BitLocker volume: the image holds it unencrypted then, so it is not
	// encrypted after a restore. nil means not known: snapshots of agents
	// before this field, and partitions not read through a shadow copy
	// (read raw, a BitLocker volume keeps its header, see
	// imaging.IsBitLockerRaw). Older programs ignore the field.
	BitLocker *bool  `json:"bitlocker,omitempty"`
	BlockSize uint32 `json:"block_size,omitempty"`
	Blocks    uint64 `json:"blocks,omitempty"`
	// Maps are MapBlobs; concatenated they hold one ID per block.
	Maps []ID `json:"maps,omitempty"`
	// StoredBytes is the size of all blocks that carry data.
	StoredBytes uint64 `json:"stored_bytes,omitempty"`
	// UnreadableBytes (0.72, #141) is how much of the partition the disk
	// could not read (media errors); the image holds zeros there, so files
	// in those places are damaged in this backup. UnreadableRanges are the
	// first MaxUnreadableRanges of the places (offsets in the partition),
	// UnreadableCount the number of all of them. Older programs ignore the
	// fields; images without them were read completely.
	UnreadableBytes  uint64      `json:"unreadable_bytes,omitempty"`
	UnreadableRanges []ByteRange `json:"unreadable_ranges,omitempty"`
	UnreadableCount  int         `json:"unreadable_count,omitempty"`
}

// MaxUnreadableRanges bounds the unreadable places a partition image lists.
const MaxUnreadableRanges = 32

// ByteRange is a run of bytes, Offset from the start of a partition.
type ByteRange struct {
	Offset uint64 `json:"offset"`
	Length uint64 `json:"length"`
}

// UnreadableBytes is how much of the disk's partitions could not be read
// when it was backed up (PartitionImage.UnreadableBytes).
func (d DiskImage) UnreadableBytes() uint64 {
	var n uint64
	for _, p := range d.Partitions {
		n += p.UnreadableBytes
	}
	return n
}

// UnreadableBytes is how much of the snapshot's disk images could not be
// read when they were backed up; 0 for every other snapshot.
func (sn *Snapshot) UnreadableBytes() uint64 {
	var n uint64
	for _, d := range sn.Images {
		n += d.UnreadableBytes()
	}
	return n
}

// SaveBlockMap stores the block IDs of a partition as map blobs.
func (r *Repository) SaveBlockMap(ctx context.Context, ids []ID) ([]ID, error) {
	var maps []ID
	if len(ids) == 0 {
		return maps, nil
	}
	// Map blobs are compressed and encrypted on several goroutines and
	// reach the packs in the order they were saved.
	w, err := NewBlobWriter(ctx, r, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = w.Close() }()
	for start := 0; start < len(ids); start += mapEntriesPerBlob {
		end := min(start+mapEntriesPerBlob, len(ids))
		buf := make([]byte, 0, (end-start)*len(ID{}))
		for _, id := range ids[start:end] {
			buf = append(buf, id[:]...)
		}
		id, _, err := w.Save(ctx, MapBlob, buf)
		if err != nil {
			return nil, err
		}
		maps = append(maps, id)
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return maps, nil
}

// mapReaders is how many map blobs are read at once when a block map is
// loaded (they are at most 256 KiB, so latency dominates on distant
// storage; a 16 TiB disk at 1 MiB blocks holds 2048 of them).
const mapReaders = 8

// mapWindow is how many map blobs are read ahead of the IDs taken from
// them (16 MiB at most), so that the loaded blobs and the IDs are never
// both held in full.
const mapWindow = 64

// LoadBlockMap returns the block IDs of a partition image.
func (r *Repository) LoadBlockMap(ctx context.Context, p *PartitionImage) ([]ID, error) {
	readers := 1
	// An empty map needs no repository (callers pass nil for one).
	if len(p.Maps) > 0 && (r.Concurrency() > 1 || r.ReadConcurrency() > 1) {
		readers = mapReaders
	}
	// Blocks comes from the snapshot: reserve for at most 1 Mi entries up
	// front (a 1 TiB disk in 1 MiB blocks), the rest grows with what the maps
	// really hold (0.71 S9).
	ids := make([]ID, 0, min(p.Blocks, 1<<20))
	blobs := make([][]byte, min(mapWindow, len(p.Maps)))
	errs := make([]error, len(blobs))
	for start := 0; start < len(p.Maps); start += mapWindow {
		maps := p.Maps[start:min(start+mapWindow, len(p.Maps))]
		// Every reader ends on its own (no queue to block on when one fails).
		var wg sync.WaitGroup
		var next atomic.Int64
		for range min(readers, len(maps)) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					j := int(next.Add(1)) - 1
					if j >= len(maps) || ctx.Err() != nil {
						return
					}
					blobs[j], errs[j] = r.LoadBlob(ctx, MapBlob, maps[j])
				}
			}()
		}
		wg.Wait()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for j, m := range maps {
			b := blobs[j]
			if errs[j] != nil {
				return nil, fmt.Errorf("block map %s: %w", m.Short(), errs[j])
			}
			if len(b)%len(ID{}) != 0 {
				return nil, fmt.Errorf("block map %s: bad length %d", m.Short(), len(b))
			}
			for i := 0; i < len(b); i += len(ID{}) {
				var id ID
				copy(id[:], b[i:])
				ids = append(ids, id)
			}
			blobs[j], errs[j] = nil, nil
		}
	}
	if uint64(len(ids)) != p.Blocks {
		return nil, fmt.Errorf("block map has %d entries, partition has %d blocks", len(ids), p.Blocks)
	}
	return ids, nil
}
