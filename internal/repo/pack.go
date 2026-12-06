package repo

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
)

// Pack file layout:
//
//	blob_0 | blob_1 | ... | blob_n | header (JSON) | header length (uint32 LE)
//
// Each blob is stored either raw or zstd-compressed. The header lists every
// blob with its offset, so a pack can be fully understood without the index;
// the index is only an accelerator and can be rebuilt from pack headers.
// The pack's name is the SHA-256 of its whole content.

// PackedBlob describes one blob inside a pack.
type PackedBlob struct {
	Type   BlobType `json:"t"`
	ID     ID       `json:"id"`
	Offset uint32   `json:"o"`
	Length uint32   `json:"l"`           // stored length
	Raw    uint32   `json:"u,omitempty"` // uncompressed length; 0 = stored raw
}

const packTrailerLen = 4

// maxPackHeader bounds header reads from corrupt/hostile packs.
const maxPackHeader = 64 << 20

// maxBlobRaw bounds the decompressed size of one blob. Data blobs are at
// most 8 MiB (chunker) and disk blocks 1 MiB; trees of very large folders
// and block maps are the biggest blobs.
const maxBlobRaw = 1 << 30

// maxStoredBlob bounds the stored (compressed, encrypted) size of one blob: a
// blob of maxBlobRaw that does not compress, plus the compressor's and the
// cipher's overhead.
const maxStoredBlob = maxBlobRaw + 1<<20

type packBuilder struct {
	buf   []byte
	blobs []PackedBlob
	// size is the pack size the repository fills up to: the buffer is made
	// that large (plus room for the last blob and the header) on the first
	// blob, as growing it cost about a tenth of a backup's CPU time, all of
	// it under the repository lock (0.65 profile).
	size int
}

// packRoom is the room made beyond a pack's size for the blob that crosses
// it and the header: a quarter (4 MiB of a 16 MiB pack; chunks average 1
// MiB, a larger one grows the buffer once).
func packRoom(size int) int { return size/4 + 64<<10 }

func (p *packBuilder) add(t BlobType, id ID, stored []byte, rawLen int) {
	if p.buf == nil && p.size > 0 {
		p.buf = make([]byte, 0, p.size+packRoom(p.size))
	}
	p.blobs = append(p.blobs, PackedBlob{
		Type:   t,
		ID:     id,
		Offset: uint32(len(p.buf)),  // #nosec G115 -- a pack holds a few hundred MiB at most, far below 4 GiB
		Length: uint32(len(stored)), // #nosec G115 -- a pack holds a few hundred MiB at most, far below 4 GiB
		Raw:    uint32(rawLen),      // #nosec G115 -- a pack holds a few hundred MiB at most, far below 4 GiB
	})
	p.buf = append(p.buf, stored...)
}

func (p *packBuilder) len() int { return len(p.buf) }

// finish appends the (sealed) header and returns the complete pack. Its ID
// is the Hash of it, which the upload computes outside the repository lock.
func (p *packBuilder) finish(seal func([]byte) []byte) ([]byte, []PackedBlob, error) {
	hdr, err := json.Marshal(p.blobs)
	if err != nil {
		return nil, nil, err
	}
	hdr = seal(hdr)
	out := append(p.buf, hdr...)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(hdr))) // #nosec G115 -- a pack holds a few hundred MiB at most, far below 4 GiB
	return out, p.blobs, nil
}

func parsePackHeader(hdr []byte) ([]PackedBlob, error) {
	var blobs []PackedBlob
	if err := json.Unmarshal(hdr, &blobs); err != nil {
		return nil, fmt.Errorf("pack header: %w", err)
	}
	return blobs, nil
}

func packName(id ID) string {
	s := id.String()
	return "data/" + s[:2] + "/" + s
}
