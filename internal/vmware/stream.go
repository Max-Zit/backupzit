package vmware

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"

	"github.com/max-zit/backupzit/internal/repo"
)

// Through vCenter a disk is restored as a streamOptimized VMDK, imported
// with ImportVApp (#192): vCenter turns a monolithicSparse upload into an
// eager-zeroed thick disk whatever CopyVirtualDisk is asked for, but it
// creates the disk of an import thin. An import needs the exact length of
// the stream before the upload, so the grains are zlib "stored" (not
// compressed): every grain then has the same length, and the size follows
// from the block map alone. On the wire this is as much as the sparse
// upload: only blocks that hold data.

const (
	streamGDAtEnd      = math.MaxUint64
	streamFlagNewline  = 1 << 0
	streamFlagComp     = 1 << 16
	streamFlagMarkers  = 1 << 17
	streamMarkerGT     = 1
	streamMarkerGD     = 2
	streamMarkerFooter = 3
	streamGTSectors    = sparseGTEs * 4 / 512
)

// streamHeader is the SparseExtentHeader of VMware's "Virtual Disk Format
// 1.1".
type streamHeader struct {
	Magic              uint32
	Version            uint32
	Flags              uint32
	Capacity           uint64
	GrainSize          uint64
	DescriptorOffset   uint64
	DescriptorSize     uint64
	NumGTEsPerGT       uint32
	RGDOffset          uint64
	GDOffset           uint64
	OverHead           uint64
	UncleanShutdown    uint8
	SingleEndLineChar  byte
	NonEndLineChar     byte
	DoubleEndLineChar1 byte
	DoubleEndLineChar2 byte
	CompressAlgorithm  uint16
	Pad                [433]byte
}

// storedGrain compresses a grain without compression; its length does not
// depend on the data.
func storedGrain(dst *bytes.Buffer, grain []byte) error {
	dst.Reset()
	zw, err := zlib.NewWriterLevel(dst, zlib.NoCompression)
	if err != nil {
		return err
	}
	if _, err := zw.Write(grain); err != nil {
		return err
	}
	return zw.Close()
}

var storedGrainLen = sync.OnceValue(func() int {
	var b bytes.Buffer
	if err := storedGrain(&b, make([]byte, sparseGrainBytes)); err != nil {
		panic(err)
	}
	return b.Len()
})

// grainRecordSectors: a grain marker (12 bytes) and the stored grain,
// padded to whole sectors.
func grainRecordSectors() uint64 {
	return uint64(12+storedGrainLen()+511) / 512 // #nosec G115 -- a constant of about 64 KiB
}

// streamLayout describes the streamOptimized VMDK of a disk image.
type streamLayout struct {
	capacity    uint64   // sectors
	grains      []uint64 // grain numbers with data, ascending
	gtCount     uint64
	gdSectors   uint64
	desc        []byte
	descSectors uint64
}

func newStreamLayout(size uint64, grains []uint64, adapter string) (*streamLayout, error) {
	if size > maxSparseCapacity {
		return nil, fmt.Errorf("disk size %d is larger than vSphere allows", size)
	}
	l := &streamLayout{capacity: (size + 511) / 512, grains: grains}
	totalGrains := (l.capacity + sparseGrainSectors - 1) / sparseGrainSectors
	l.gtCount = (totalGrains + sparseGTEs - 1) / sparseGTEs
	if n := len(grains); n > 0 && grains[n-1] >= totalGrains {
		return nil, fmt.Errorf("the disk image has data beyond its size of %d bytes", size)
	}
	l.gdSectors = (l.gtCount*4 + 511) / 512
	cyl := min(max(l.capacity/(255*63), 1), 65535)
	l.desc = []byte(fmt.Sprintf("# Disk DescriptorFile\nversion=1\nCID=fffffffe\nparentCID=ffffffff\ncreateType=\"streamOptimized\"\n\n"+
		"# Extent description\nRW %d SPARSE \"disk.vmdk\"\n\n# The Disk Data Base\n#DDB\n\n"+
		"ddb.adapterType = \"%s\"\nddb.geometry.cylinders = \"%d\"\nddb.geometry.heads = \"255\"\nddb.geometry.sectors = \"63\"\nddb.virtualHWVersion = \"4\"\n",
		l.capacity, adapter, cyl))
	l.descSectors = uint64(len(l.desc)+511) / 512 // #nosec G115 -- a short text
	// Grain table entries hold the sector of each grain as 32 bits.
	if l.Size()/512 > math.MaxUint32 {
		return nil, errors.New("more than 2 TiB of data does not fit a VMDK upload")
	}
	return l, nil
}

// Size is the length of the VMDK stream in bytes: header and descriptor,
// the grains, a marker and a table for every grain table, the grain
// directory with its marker, the footer with its marker and the
// end-of-stream marker.
func (l *streamLayout) Size() int64 {
	sectors := 1 + l.descSectors +
		uint64(len(l.grains))*grainRecordSectors() +
		l.gtCount*(1+streamGTSectors) +
		1 + l.gdSectors +
		2 + 1
	return int64(sectors * 512) // #nosec G115 -- limited by maxSparseCapacity
}

func (l *streamLayout) header(gdOffset uint64) streamHeader {
	return streamHeader{
		Magic: 0x564d444b, Version: 3, Flags: streamFlagNewline | streamFlagComp | streamFlagMarkers,
		Capacity: l.capacity, GrainSize: sparseGrainSectors,
		DescriptorOffset: 1, DescriptorSize: l.descSectors,
		NumGTEsPerGT: sparseGTEs, GDOffset: gdOffset,
		OverHead:          1 + l.descSectors,
		SingleEndLineChar: '\n', NonEndLineChar: ' ', DoubleEndLineChar1: '\r', DoubleEndLineChar2: '\n',
		CompressAlgorithm: 1,
	}
}

// sectorWriter writes whole sectors and counts them.
type sectorWriter struct {
	w io.Writer
	n uint64 // bytes written
}

func (o *sectorWriter) sector() uint64 { return o.n / 512 }

// padded writes b and zeros up to the next sector boundary.
func (o *sectorWriter) padded(b []byte) error {
	if rem := len(b) % 512; rem != 0 {
		b = append(b, make([]byte, 512-rem)...)
	}
	if _, err := o.w.Write(b); err != nil {
		return err
	}
	o.n += uint64(len(b))
	return nil
}

func (o *sectorWriter) value(v any) error {
	var b bytes.Buffer
	if err := binary.Write(&b, binary.LittleEndian, v); err != nil {
		return err
	}
	return o.padded(b.Bytes())
}

// marker writes a metadata marker announcing numSectors of metadata.
func (o *sectorWriter) marker(numSectors uint64, kind uint32) error {
	m := make([]byte, 512)
	binary.LittleEndian.PutUint64(m[0:], numSectors)
	binary.LittleEndian.PutUint32(m[12:], kind)
	return o.padded(m)
}

// writeStream writes the streamOptimized VMDK of l to w. Its grains come
// from blocks, called with each block that holds data in turn: it returns
// the block's grains (data padded to whole grains).
func (l *streamLayout) writeStream(w io.Writer, grainsOf func(yield func(first uint64, data []byte) error) error) error {
	o := &sectorWriter{w: w}
	h := l.header(streamGDAtEnd)
	if err := o.value(&h); err != nil {
		return err
	}
	if err := o.padded(append([]byte(nil), l.desc...)); err != nil {
		return err
	}
	gd := make([]uint32, l.gtCount)
	gt := make([]uint32, sparseGTEs)
	table := uint64(0) // the grain table being filled
	flush := func(upTo uint64) error {
		// Every grain table is written, also an empty one, so that each
		// grain directory entry points to a table.
		for ; table < upTo; table++ {
			if err := o.marker(streamGTSectors, streamMarkerGT); err != nil {
				return err
			}
			gd[table] = uint32(o.sector()) // #nosec G115 -- checked by newStreamLayout
			if err := o.value(gt); err != nil {
				return err
			}
			clear(gt)
		}
		return nil
	}
	var z bytes.Buffer
	next := 0 // index into l.grains
	record := make([]byte, 0, 12+storedGrainLen())
	err := grainsOf(func(first uint64, data []byte) error {
		if len(data)%sparseGrainBytes != 0 {
			return fmt.Errorf("block data of %d bytes is not whole grains", len(data))
		}
		for k := 0; k < len(data); k += sparseGrainBytes {
			g := first + uint64(k/sparseGrainBytes) // #nosec G115 -- k is not negative
			if next >= len(l.grains) || l.grains[next] != g {
				return fmt.Errorf("grain %d is not in the block map", g)
			}
			next++
			if err := flush(g / sparseGTEs); err != nil {
				return err
			}
			if err := storedGrain(&z, data[k:k+sparseGrainBytes]); err != nil {
				return err
			}
			if z.Len() != storedGrainLen() {
				return fmt.Errorf("stored grain of %d bytes, expected %d", z.Len(), storedGrainLen())
			}
			gt[g%sparseGTEs] = uint32(o.sector()) // #nosec G115 -- checked by newStreamLayout
			record = record[:12]
			binary.LittleEndian.PutUint64(record[0:], g*sparseGrainSectors)
			binary.LittleEndian.PutUint32(record[8:], uint32(z.Len())) // #nosec G115 -- about 64 KiB
			record = append(record, z.Bytes()...)
			if err := o.padded(record); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if next != len(l.grains) {
		return fmt.Errorf("%d of %d grains were written", next, len(l.grains))
	}
	if err := flush(l.gtCount); err != nil {
		return err
	}
	if err := o.marker(l.gdSectors, streamMarkerGD); err != nil {
		return err
	}
	gdOffset := o.sector()
	gdBytes := make([]byte, l.gdSectors*512)
	for i, v := range gd {
		binary.LittleEndian.PutUint32(gdBytes[i*4:], v)
	}
	if err := o.padded(gdBytes); err != nil {
		return err
	}
	if err := o.marker(1, streamMarkerFooter); err != nil {
		return err
	}
	f := l.header(gdOffset)
	if err := o.value(&f); err != nil {
		return err
	}
	if err := o.padded(make([]byte, 512)); err != nil { // end-of-stream marker
		return err
	}
	if int64(o.n) != l.Size() { // #nosec G115 -- the size of a stream
		return fmt.Errorf("the VMDK stream has %d bytes, expected %d", o.n, l.Size())
	}
	return nil
}

// imageGrains feeds the blocks of a disk image that hold data to yield,
// padded to whole grains, reporting progress for every block (also empty
// ones).
func imageGrains(ctx context.Context, r *repo.Repository, p *repo.PartitionImage, ids []repo.ID, progress func(uint64)) func(yield func(uint64, []byte) error) error {
	per := uint64(p.BlockSize / sparseGrainBytes)
	return func(yield func(uint64, []byte) error) error {
		for i, id := range ids {
			off := uint64(i) * uint64(p.BlockSize) // #nosec G115 -- block sizes are positive
			n := uint64(0)
			if off < p.Length {
				n = min(uint64(p.BlockSize), p.Length-off)
			}
			if id.IsNull() {
				progress(n)
				continue
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			data, err := r.LoadBlob(ctx, repo.DataBlob, id)
			if err != nil {
				return fmt.Errorf("block %d: %w", i, err)
			}
			if uint64(len(data)) != n {
				return fmt.Errorf("block %d has %d bytes, expected %d", i, len(data), n)
			}
			if pad := (sparseGrainBytes - n%sparseGrainBytes) % sparseGrainBytes; pad > 0 {
				data = append(data, make([]byte, pad)...)
			}
			if err := yield(uint64(i)*per, data); err != nil {
				return err
			}
			progress(n)
		}
		return nil
	}
}
