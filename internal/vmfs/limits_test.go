package vmfs

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/masahiro331/go-ext4-filesystem/ext4"
	"github.com/masahiro331/go-xfs-filesystem/xfs"
)

// 0.85 D1 and D2: how much a listing reads and keeps has a bound, and the
// folders of real volumes are far below it and listed completely.

// sparseDisk is a disk of zeros except for its parts.
type sparseDisk struct {
	size  int64
	parts []diskPart
}

// diskPart is data at off: b, or n pieces of size bytes made when read.
type diskPart struct {
	off     int64
	b       []byte
	n, size int64
	piece   func(i int64, b []byte)
	last    *struct { // the piece made last
		i int64
		b []byte
	}
}

func (d *sparseDisk) ReadAt(b []byte, off int64) (int, error) {
	if off < 0 || off >= d.size {
		return 0, io.EOF
	}
	n, err := int64(len(b)), error(nil)
	if off+n > d.size {
		n, err = d.size-off, io.EOF
	}
	b = b[:n]
	clear(b)
	put := func(at int64, p []byte) {
		if at < off+n && at+int64(len(p)) > off {
			copy(b[max(at-off, 0):], p[max(off-at, 0):])
		}
	}
	for j := range d.parts {
		p := &d.parts[j]
		if p.piece == nil {
			put(p.off, p.b)
			continue
		}
		for i := max(off-p.off, 0) / p.size; i < p.n && p.off+i*p.size < off+n; i++ {
			if p.last == nil || p.last.i != i {
				if p.last == nil {
					p.last = &struct {
						i int64
						b []byte
					}{b: make([]byte, p.size)}
				}
				clear(p.last.b)
				p.last.i = i
				p.piece(i, p.last.b)
			}
			put(p.off+i*p.size, p.last.b)
		}
	}
	return int(n), err
}

// ext4Disk has a root folder of blocks directory blocks, made by dir, and
// inodes files (from inode 11 on, each a regular file of its number of
// bytes).
func ext4Disk(logBlock uint32, blocksPerGroup, inodes uint32, blocks int64, dir func(i int64, b []byte)) *sparseDisk {
	le := binary.LittleEndian
	bs := int64(1024) << logBlock
	perGroup := (inodes + 11 + 7) &^ 7
	first := uint32(0)
	if logBlock == 0 {
		first = 1
	}
	itable := int64(2000)
	data := itable + (int64(perGroup)*256+bs-1)/bs
	groups := (data+blocks)/int64(blocksPerGroup) + 1
	sb := make([]byte, 1024)
	le.PutUint32(sb[0:], uint32(groups)*perGroup)
	le.PutUint32(sb[4:], uint32(groups)*blocksPerGroup+first)
	le.PutUint32(sb[20:], first)
	le.PutUint32(sb[24:], logBlock)
	le.PutUint32(sb[32:], blocksPerGroup)
	le.PutUint32(sb[40:], perGroup)
	le.PutUint16(sb[56:], 0xEF53)
	le.PutUint16(sb[88:], 256)
	gd := make([]byte, 32)
	le.PutUint32(gd[8:], uint32(itable))
	return &sparseDisk{size: (groups*int64(blocksPerGroup) + int64(first)) * bs, parts: []diskPart{
		{off: 1024, b: sb},
		{off: int64(first+1) * bs, b: gd},
		{off: itable * bs, n: int64(perGroup), size: 256, piece: func(i int64, b []byte) {
			switch {
			case i == 1: // the root folder
				le.PutUint16(b, 0o40755)
				le.PutUint32(b[4:], uint32(blocks*bs))
				le.PutUint32(b[32:], 0x80000)
				le.PutUint16(b[40:], 0xF30A)
				le.PutUint16(b[44:], 4)
				n := 0
				for at := int64(0); at < blocks; at += 30000 {
					e := b[52+n*12:]
					le.PutUint32(e, uint32(at))
					le.PutUint16(e[4:], uint16(min(blocks-at, 30000)))
					le.PutUint32(e[8:], uint32(data+at))
					n++
				}
				le.PutUint16(b[42:], uint16(n))
			case i >= 10:
				le.PutUint16(b, 0o100644)
				le.PutUint32(b[4:], uint32(i+1))
			}
		}},
		{off: data * bs, n: blocks, size: bs, piece: dir},
	}}
}

// ext4Names fills a directory block with names of 8 bytes for the inodes
// from first on, count at most.
func ext4Names(b []byte, first uint32, count int64) {
	le := binary.LittleEndian
	for i := int64(0); i < count; i++ {
		e := b[i*16:]
		le.PutUint32(e, first+uint32(i))
		le.PutUint16(e[4:], 16)
		e[6], e[7] = 8, 1
		copy(e[8:], fmt.Sprintf("%08x", first+uint32(i)))
	}
	if rest := b[count*16:]; len(rest) > 0 {
		le.PutUint16(rest[4:], uint16(len(rest)))
	}
}

func openFS(d *sparseDisk, fs string) (FS, error) { return Open(Volume{FS: fs, Size: d.size, r: d}) }

func TestExt4SmallGroups(t *testing.T) {
	le := binary.LittleEndian
	for _, n := range []uint32{1, 8, 248} {
		// 60 GiB of 1 KiB blocks, of which only the superblock is written.
		sb := make([]byte, 1024)
		blocks := uint32(60 << 20)
		groups := (blocks-1-1)/n + 1
		le.PutUint32(sb[0:], groups)
		le.PutUint32(sb[4:], blocks)
		le.PutUint32(sb[20:], 1)
		le.PutUint32(sb[32:], n)
		le.PutUint32(sb[40:], 1)
		le.PutUint16(sb[56:], 0xEF53)
		le.PutUint16(sb[88:], 128)
		le.PutUint32(sb[96:], 0x80)
		within(t, "small groups", func() {
			if _, err := openFS(&sparseDisk{size: 60 << 30, parts: []diskPart{{off: 1024, b: sb}}}, "ext4"); err == nil || !strings.Contains(err.Error(), "implausible") {
				t.Errorf("%d blocks per group: %v", n, err)
			}
		})
	}
	// 256 is the smallest value of mke2fs, for every block size; the
	// descriptors of its many groups are not kept.
	for log := uint32(0); log <= 6; log++ {
		d := ext4Disk(log, 256, 100, 1, func(_ int64, b []byte) { ext4Names(b, 11, 50) })
		grow := int64(4<<20) - int64(le.Uint32(d.parts[0].b[4:]))/256 // to 4 Mi groups
		le.PutUint32(d.parts[0].b[4:], le.Uint32(d.parts[0].b[4:])+uint32(grow*256))
		le.PutUint32(d.parts[0].b[0:], le.Uint32(d.parts[0].b[0:])+uint32(grow)*le.Uint32(d.parts[0].b[40:]))
		d.size += grow * 256 * 1024 << log
		within(t, "groups of 256 blocks", func() {
			f, err := openFS(d, "ext4")
			if err != nil {
				t.Errorf("block size %d: %v", 1024<<log, err)
				return
			}
			if es, err := f.List("/"); err != nil || len(es) != 50 {
				t.Errorf("block size %d: %d entries, %v", 1024<<log, len(es), err)
			}
		})
	}
}

func TestExt4FolderLimit(t *testing.T) {
	defer func(n int) { ext4.MaxDirEntries = n }(ext4.MaxDirEntries)
	ext4.MaxDirEntries = 5000
	for _, n := range []int64{5000, 5001} {
		f, err := openFS(ext4Disk(2, 32768, 6000, n/256+1, func(i int64, b []byte) { ext4Names(b, 11+uint32(i)*256, min(n-i*256, 256)) }), "ext4")
		if err != nil {
			t.Fatal(err)
		}
		es, err := f.List("/")
		if n == 5000 && (err != nil || len(es) != 5000) {
			t.Errorf("%d names: %d entries, %v", n, len(es), err)
		}
		if n == 5001 && (err == nil || len(es) > 0 || !strings.Contains(err.Error(), "too large")) {
			t.Errorf("%d names: %d entries, %v", n, len(es), err)
		}
	}
}

// Very many names of a few files, as a crafted folder has them, share the
// inodes and end at the limit.
func TestExt4RepeatedNames(t *testing.T) {
	defer func(n int) { ext4.MaxDirEntries = n }(ext4.MaxDirEntries)
	ext4.MaxDirEntries = 100000
	f, err := openFS(ext4Disk(2, 32768, 100, 60000, func(_ int64, b []byte) {
		for i := 0; i+12 <= len(b); i += 12 {
			binary.LittleEndian.PutUint32(b[i:], 11)
			binary.LittleEndian.PutUint16(b[i+4:], 12)
			b[i+6], b[i+7] = 1, 1
			b[i+8] = 'a'
		}
	}), "ext4")
	if err != nil {
		t.Fatal(err)
	}
	within(t, "20 million names", func() {
		if _, err := f.List("/"); err == nil || !strings.Contains(err.Error(), "too large") {
			t.Errorf("list: %v", err)
		}
	})
}

// manyFiles is a million with BACKUPZIT_TEST_SLOW, which takes a while.
func manyFiles() int64 {
	if os.Getenv("BACKUPZIT_TEST_SLOW") != "" {
		return 1000000
	}
	return 50000
}

// A folder of very many files is listed completely.
func TestExt4ManyFiles(t *testing.T) {
	n := manyFiles()
	f, err := openFS(ext4Disk(2, 32768, uint32(n), n/256+1, func(i int64, b []byte) { ext4Names(b, 11+uint32(i)*256, max(min(n-i*256, 256), 0)) }), "ext4")
	if err != nil {
		t.Fatal(err)
	}
	es, err := f.List("/")
	if err != nil || int64(len(es)) != n {
		t.Fatalf("%d entries, %v", len(es), err)
	}
	for i, e := range es {
		if ino := uint64(i) + 11; e.ID != ino || e.Name != fmt.Sprintf("%08x", ino) || e.Size != int64(ino) {
			t.Fatalf("entry %d: %+v", i, e)
		}
	}
}

// With 64 KiB blocks an entry can be as long as the block, which its 16 bits
// do not hold: 0 or 65535 stand for it.
func TestExt4EntryOfWholeBlock(t *testing.T) {
	for _, size := range []uint16{0, 65535} {
		f, err := openFS(ext4Disk(6, 32768, 100, 3, func(i int64, b []byte) {
			if i != 1 { // the second block is empty
				ext4Names(b, 11+uint32(i), 1)
				binary.LittleEndian.PutUint32(b[16:], 0)
			}
			binary.LittleEndian.PutUint16(b[4:], size)
		}), "ext4")
		if err != nil {
			t.Fatal(err)
		}
		if es, err := f.List("/"); err != nil || len(es) != 2 {
			t.Errorf("length %d: %d entries, %v", size, len(es), err)
		}
	}
}

func xfsBytes(v any) []byte {
	var b bytes.Buffer
	if err := binary.Write(&b, binary.BigEndian, v); err != nil {
		panic(err)
	}
	return b.Bytes()
}

func xfsExtent(off, block, count uint64) []byte {
	be := binary.BigEndian
	return be.AppendUint64(be.AppendUint64(nil, off<<9|block>>43), block<<21|count)
}

// xfsDisk is an XFS (V4) of one group; its root folder has the extents given.
// The inodes from inode 128 on are the root folder and files.
func xfsDisk(blockSize uint32, dirblklog uint8, blocks uint32, files int64, extents ...[]byte) *sparseDisk {
	blocklog := uint8(9)
	for 1<<blocklog < blockSize {
		blocklog++
	}
	agblklog := uint8(1)
	for 1<<agblklog < blocks {
		agblklog++
	}
	sb := xfs.SuperBlock{Magicnum: xfs.XFS_SB_MAGIC, BlockSize: blockSize, Dblocks: uint64(blocks), Rootino: 64 << (blocklog - 8), Agblocks: blocks, Agcount: 1,
		Sectsize: 512, Inodesize: 256, Inopblock: uint16(blockSize / 256), Blocklog: blocklog, Sectlog: 9, Inodelog: 8, Inopblog: blocklog - 8, Agblklog: agblklog, Dirblklog: dirblklog}
	root := append(xfsBytes(xfs.InodeCoreBase{Magic: xfs.XFS_DINODE_MAGIC, Mode: 0o040755, Version: 2, Format: xfs.XFS_DINODE_FMT_EXTENTS, Nextents: uint32(len(extents))}), bytes.Join(extents, nil)...)
	file := xfsBytes(xfs.InodeCoreBase{Magic: xfs.XFS_DINODE_MAGIC, Mode: 0o100644, Version: 2, Format: xfs.XFS_DINODE_FMT_EXTENTS})
	return &sparseDisk{size: int64(blocks) * int64(blockSize), parts: []diskPart{
		{off: 0, b: xfsBytes(sb)},
		{off: 512, b: xfsBytes(xfs.AGF{Magicnum: xfs.XFS_AGF_MAGIC})},
		{off: 1024, b: xfsBytes(xfs.AGI{Magicnum: xfs.XFS_AGI_MAGIC})},
		{off: 1536, b: xfsBytes(xfs.AGFL{Magicnum: xfs.XFS_AGFL_MAGIC})},
		{off: 64 * int64(blockSize), b: root},
		{off: 64*int64(blockSize) + 256, n: files, size: 256, piece: func(i int64, b []byte) {
			copy(b, file)
			binary.BigEndian.PutUint64(b[56:], uint64(i)) // size
		}},
	}}
}

// xfsNames fills a directory data block with names for the inodes from first
// on, count at most; the rest is unused.
func xfsNames(b []byte, first uint64, count int64) {
	be := binary.BigEndian
	be.PutUint32(b, xfs.XFS_DIR2_DATA_MAGIC)
	b = b[16:]
	for ; count > 0 && len(b) >= 24; count-- {
		be.PutUint64(b, first)
		b[8] = 8
		copy(b[9:], fmt.Sprintf("%08x", first))
		first++
		b = b[24:]
	}
	if len(b) > 0 {
		be.PutUint16(b, xfs.XFS_DIR2_DATA_FREE_TAG)
		be.PutUint16(b[2:], uint16(len(b)))
	}
}

func TestXFSFolderBlocks(t *testing.T) {
	// The first block of one extent of a million blocks says "directory", the
	// others are holes in the image: a directory block ends after at most
	// 64 KiB.
	d := xfsDisk(4096, 0, 1<<21, 0, xfsExtent(0, 1000, 1<<20-1))
	d.parts = append(d.parts, diskPart{off: 1000 * 4096, b: binary.BigEndian.AppendUint32(nil, xfs.XFS_DIR2_DATA_MAGIC)})
	within(t, "one extent of 4 GiB", func() {
		f, err := openFS(d, "xfs")
		if err != nil {
			t.Error(err)
			return
		}
		if _, err := f.List("/"); err == nil {
			t.Error("the folder was listed")
		}
	})
	if _, err := openFS(xfsDisk(4096, 5, 4096, 0), "xfs"); err == nil || !strings.Contains(err.Error(), "implausible") {
		t.Errorf("directory blocks of 128 KiB: %v", err)
	}

	// Every combination mkfs.xfs makes: directory blocks from one block of the
	// filesystem to 64 KiB, here in extents that also end inside them.
	for blockSize := uint32(512); blockSize <= 65536; blockSize *= 2 {
		for log := uint8(0); blockSize<<log <= 65536; log++ {
			if blockSize<<log < 4096 {
				continue
			}
			per := uint64(1) << log
			dirSize := int64(blockSize) << log
			names := min((dirSize-16)/24, 100)
			extents := [][]byte{xfsExtent(0, 5000, per), xfsExtent(2*per, 7000, 2*per)}
			at := map[int64]int64{5000: 0, 7000: 1, 7000 + int64(per): 2} // where each directory block begins
			if per > 1 {
				extents = [][]byte{xfsExtent(0, 5000, per+1), xfsExtent(per+1, 6000, per-1), xfsExtent(4*per, 7000, per)}
			}
			d := xfsDisk(blockSize, log, 1<<14, 400, extents...)
			content := func(i int64) []byte {
				b := make([]byte, dirSize)
				xfsNames(b, 64<<(bitLen(blockSize)-8)+1+uint64(i*names), names)
				return b
			}
			put := func(block int64, b []byte) {
				d.parts = append(d.parts, diskPart{off: block * int64(blockSize), b: b})
			}
			if per > 1 {
				put(5000, content(0))
				second := content(1)
				put(5000+int64(per), second[:blockSize])
				put(6000, second[blockSize:])
				put(7000, content(2))
			} else {
				for block, i := range at {
					put(block, content(i))
				}
			}
			f, err := openFS(d, "xfs")
			if err != nil {
				t.Fatal(err)
			}
			es, err := f.List("/")
			if err != nil || int64(len(es)) != 3*names {
				t.Errorf("blocks of %d, folders of %d: %d entries, want %d, %v", blockSize, dirSize, len(es), 3*names, err)
			}
			for i, e := range es {
				if e.Size != int64(i) {
					t.Fatalf("entry %d: %+v", i, e)
				}
			}
		}
	}

	// The same block twice, in two extents or for two places of the folder.
	for _, second := range [][]byte{xfsExtent(1, 1000, 1), xfsExtent(8, 1000, 2)} {
		d := xfsDisk(4096, 0, 4096, 10, xfsExtent(0, 1000, 1), second)
		b := make([]byte, 4096)
		xfsNames(b, 64*16+1, 5)
		d.parts = append(d.parts, diskPart{off: 1000 * 4096, b: b})
		f, err := openFS(d, "xfs")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.List("/"); err == nil || !strings.Contains(err.Error(), "used twice") {
			t.Errorf("block used twice: %v", err)
		}
	}
}

func bitLen(n uint32) (l uint8) {
	for ; n > 1; n /= 2 {
		l++
	}
	return l
}

func TestXFSFolderLimit(t *testing.T) {
	defer func(n int) { xfs.MaxDirEntries = n }(xfs.MaxDirEntries)
	xfs.MaxDirEntries = 5000
	const first = 64*16 + 1
	for _, n := range []int64{5000, 5001} {
		for _, free := range []bool{false, true} {
			d := xfsDisk(4096, 0, 1<<14, 6000, xfsExtent(0, 5000, 40))
			d.parts = append(d.parts, diskPart{off: 5000 * 4096, n: 40, size: 4096, piece: func(i int64, b []byte) {
				xfsNames(b, uint64(first+i*170), max(min(n-i*170, 170), 0))
			}})
			if free { // files that are deleted count too
				d.parts = append(d.parts, diskPart{off: 64*4096 + 256, n: 6000, size: 256, piece: func(_ int64, b []byte) {
					copy(b, xfsBytes(xfs.InodeCoreBase{Magic: xfs.XFS_DINODE_MAGIC, Version: 2, Format: xfs.XFS_DINODE_FMT_EXTENTS}))
				}})
			}
			f, err := openFS(d, "xfs")
			if err != nil {
				t.Fatal(err)
			}
			es, err := f.List("/")
			want := int(n)
			if free {
				want = 0
			}
			if n == 5000 && (err != nil || len(es) != want) {
				t.Errorf("%d names: %d entries, %v", n, len(es), err)
			}
			if n == 5001 && (err == nil || len(es) > 0 || !strings.Contains(err.Error(), "too large")) {
				t.Errorf("%d names: %d entries, %v", n, len(es), err)
			}
		}
	}
}

// A folder of very many files is listed completely.
func TestXFSManyFiles(t *testing.T) {
	n := manyFiles()
	const first = 64*16 + 1
	blocks := n/2730 + 1 // directory blocks of 64 KiB
	d := xfsDisk(4096, 4, 1<<20, n, xfsExtent(0, 1<<19, uint64(blocks)*16))
	d.parts = append(d.parts, diskPart{off: 4096 << 19, n: blocks, size: 65536, piece: func(i int64, b []byte) {
		xfsNames(b, uint64(first+i*2730), max(min(n-i*2730, 2730), 0))
	}})
	f, err := openFS(d, "xfs")
	if err != nil {
		t.Fatal(err)
	}
	es, err := f.List("/")
	if err != nil || int64(len(es)) != n {
		t.Fatalf("%d entries, %v", len(es), err)
	}
	for i, e := range es {
		if e.Name != fmt.Sprintf("%08x", first+i) || e.Size != int64(i) {
			t.Fatalf("entry %d: %+v", i, e)
		}
	}
}

// Many small files that name one large extent tree: a listing does not read
// it, opening one file does.
func TestXFSSharedTree(t *testing.T) {
	be := binary.BigEndian
	const files, nodes, per = 100, 9, 254
	b := make([]byte, 4096)
	xfsNames(b, 64*16+1, files)
	d := xfsDisk(4096, 0, 1<<14, 0, xfsExtent(0, 5000, 1))
	fork := make([]byte, 4+nodes*16) // level 2, all slots of the inode
	be.PutUint16(fork, 2)
	be.PutUint16(fork[2:], nodes)
	for i := range nodes {
		be.PutUint64(fork[4+nodes*8+i*8:], uint64(6000+i))
	}
	inode := append(xfsBytes(xfs.InodeCoreBase{Magic: xfs.XFS_DINODE_MAGIC, Mode: 0o100644, Version: 2, Format: xfs.XFS_DINODE_FMT_BTREE}), fork...)
	d.parts = append(d.parts, diskPart{off: 5000 * 4096, b: b},
		diskPart{off: 64*4096 + 256, n: files, size: 256, piece: func(_ int64, b []byte) { copy(b, inode) }},
		diskPart{off: 6000 * 4096, n: nodes + nodes*per, size: 4096, piece: func(i int64, b []byte) {
			be.PutUint32(b, xfs.XFS_BMAP_MAGICa)
			be.PutUint16(b[6:], per)
			if i < nodes {
				be.PutUint16(b[4:], 1)
				for j := range int64(per) {
					be.PutUint64(b[24+per*8+j*8:], uint64(6000+nodes+i*per+j))
				}
			}
		}})
	f, err := openFS(d, "xfs")
	if err != nil {
		t.Fatal(err)
	}
	within(t, "a listing", func() {
		if es, err := f.List("/"); err != nil || len(es) != files {
			t.Errorf("%d entries, %v", len(es), err)
		}
	})
	if _, _, err := f.ReadFile(fmt.Sprintf("/%08x", 64*16+1)); err != nil {
		t.Errorf("read: %v", err)
	}
}
