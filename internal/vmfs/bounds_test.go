package vmfs

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/masahiro331/go-xfs-filesystem/xfs"
)

// 0.80 S11: structures on a guest's disk that repeat or claim impossible
// sizes give an error, without endless work or gigabytes of memory.

// within fails the test when f does not end soon or allocates much.
func within(t *testing.T, what string, f func()) {
	t.Helper()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("%s: does not end", what)
	}
	runtime.ReadMemStats(&after)
	if n := after.TotalAlloc - before.TotalAlloc; n > 64<<20 {
		t.Errorf("%s: %d MiB allocated", what, n>>20)
	}
}

func TestBtrfsEmptyLeaves(t *testing.T) {
	const size, ptrs = 16384, 400
	b := &btrfsFS{cache: map[uint64]*btrfsNode{}, trees: map[uint64]*btrfsTree{}}
	b.cache[1] = &btrfsNode{level: 0, n: 0, b: make([]byte, size)}
	for level := uint64(1); level <= btrfsMaxLevel; level++ {
		n := &btrfsNode{level: uint8(level), n: ptrs, b: make([]byte, size)}
		for i := range ptrs {
			binary.LittleEndian.PutUint64(n.b[btrfsHeaderSize+i*btrfsKeyPtrSize+17:], level) // the one block of the level below
		}
		b.cache[level+1] = n
	}
	within(t, "tree of one empty leaf", func() {
		if _, err := b.seek(btrfsTree{bytenr: btrfsMaxLevel + 1, level: btrfsMaxLevel}, bkey{}); err == nil {
			t.Error("a tree of empty leaves was accepted")
		}
	})
	// An empty tree is an empty root.
	if c, err := b.seek(btrfsTree{bytenr: 1}, bkey{}); err != nil || !c.end {
		t.Errorf("empty tree: %v", err)
	}
}

// ext4Image returns testdata/ext4-links.img.gz and where its inodes are.
func ext4Image(t *testing.T) (img []byte, inode func(ino uint64) []byte) {
	t.Helper()
	gz, err := os.ReadFile("testdata/ext4-links.img.gz")
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		t.Fatal(err)
	}
	if img, err = io.ReadAll(zr); err != nil {
		t.Fatal(err)
	}
	le := binary.LittleEndian
	sb := img[1024:]
	bs := 1024 << le.Uint32(sb[24:])
	gd := img[(int(le.Uint32(sb[20:]))+1)*bs:]
	table, isize := int(le.Uint32(gd[8:]))*bs, int(le.Uint16(sb[88:]))
	return img, func(ino uint64) []byte { return img[table+(int(ino)-1)*isize:][:isize] }
}

func TestExt4CraftedInodes(t *testing.T) {
	const flags, sizeHigh, blocks = 32, 108, 40
	le := binary.LittleEndian
	open := func(img []byte) FS {
		vols, err := Volumes(bytes.NewReader(img), int64(len(img)))
		if err != nil || len(vols) == 0 {
			t.Fatalf("volumes: %v %v", vols, err)
		}
		f, err := Open(vols[0])
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	img, inode := ext4Image(t)
	file, err := open(img).Stat("/a/f")
	if err != nil {
		t.Fatal(err)
	}

	// A file without extents that claims 1 TiB: read as a hole.
	in := inode(file.ID)
	le.PutUint32(in[flags:], 0)
	le.PutUint32(in[sizeHigh:], 256)
	clear(in[blocks : blocks+60])
	within(t, "1 TiB without extents", func() {
		r, size, err := open(img).ReadFile("/a/f")
		if err != nil || size < 1<<40 {
			t.Errorf("open: %d %v", size, err)
			return
		}
		b := make([]byte, 100)
		if _, err := io.ReadFull(r, b); err != nil || !bytes.Equal(b, make([]byte, 100)) {
			t.Errorf("read: %v %q", err, b)
		}
	})
	// Its pointer blocks all name the same block.
	const ptrBlock = 1500
	bs := 1024 << le.Uint32(img[1024+24:])
	le.PutUint32(in[blocks+14*4:], ptrBlock) // triple indirect
	for i := 0; i < bs; i += 4 {
		le.PutUint32(img[ptrBlock*bs+i:], ptrBlock)
	}
	within(t, "pointer block of itself", func() {
		if _, _, err := open(img).ReadFile("/a/f"); err == nil || !strings.Contains(err.Error(), "used twice") {
			t.Errorf("pointer block used twice: %v", err)
		}
	})

	// A symbolic link with a target of 1 TiB.
	img, inode = ext4Image(t)
	link, err := open(img).List("/a")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range link {
		if e.Name == "l" {
			le.PutUint32(inode(e.ID)[sizeHigh:], 256)
		}
	}
	within(t, "endless link", func() {
		if _, _, err := open(img).ReadFile("/a/l"); err == nil {
			t.Error("a link target of 1 TiB was read")
		}
	})

	// A folder that names its block twice.
	img, inode = ext4Image(t)
	root := inode(2)
	if le.Uint16(root[blocks:]) != 0xF30A || le.Uint16(root[blocks+2:]) != 1 {
		t.Fatal("the root folder is not one extent")
	}
	le.PutUint16(root[blocks+2:], 2)
	copy(root[blocks+24:blocks+36], root[blocks+12:blocks+24])
	le.PutUint32(root[blocks+24:], 1)
	if _, err := open(img).List("/"); err == nil || !strings.Contains(err.Error(), "used twice") {
		t.Errorf("folder block used twice: %v", err)
	}
}

// xfsImage is a tiny XFS (V4, one group of 64 blocks) whose root folder has
// the file f: mode and inode fork as given.
func xfsImage(t *testing.T, change func(sb *xfs.SuperBlock), format uint8, nextents uint32, size uint64, fork []byte, put func(img []byte)) []byte {
	t.Helper()
	const bs = 4096
	img := make([]byte, 64*bs)
	be := binary.BigEndian
	write := func(off int, v any) {
		var b bytes.Buffer
		if err := binary.Write(&b, be, v); err != nil {
			t.Fatal(err)
		}
		copy(img[off:], b.Bytes())
	}
	sb := xfs.SuperBlock{Magicnum: xfs.XFS_SB_MAGIC, BlockSize: bs, Dblocks: 64, Rootino: 8 << 4, Agblocks: 64, Agcount: 1,
		Sectsize: 512, Inodesize: 256, Inopblock: 16, Blocklog: 12, Sectlog: 9, Inodelog: 8, Inopblog: 4, Agblklog: 6}
	if change != nil {
		change(&sb)
	}
	write(0, sb)
	write(512, xfs.AGF{Magicnum: xfs.XFS_AGF_MAGIC})
	write(1024, xfs.AGI{Magicnum: xfs.XFS_AGI_MAGIC})
	write(1536, xfs.AGFL{Magicnum: xfs.XFS_AGFL_MAGIC})
	const inodes = 8 * bs
	write(inodes, xfs.InodeCoreBase{Magic: xfs.XFS_DINODE_MAGIC, Mode: 0o040755, Version: 2, Format: xfs.XFS_DINODE_FMT_LOCAL})
	// Short form: one entry, parent, then name length, offset, name, inode.
	copy(img[inodes+100:], []byte{1, 0, 0, 0, 0, 8 << 4, 1, 0, 0x60, 'f', 0, 0, 0, 8<<4 + 1})
	write(inodes+256, xfs.InodeCoreBase{Magic: xfs.XFS_DINODE_MAGIC, Mode: 0o100644, Version: 2, Format: format, Nextents: nextents, Size: size})
	copy(img[inodes+256+100:], fork)
	if put != nil {
		put(img)
	}
	return img
}

func TestXFSCrafted(t *testing.T) {
	be := binary.BigEndian
	open := func(img []byte) (FS, error) {
		return Open(Volume{FS: "xfs", Size: int64(len(img)), r: bytes.NewReader(img)})
	}
	extent := func(off, block, count uint64) []byte {
		b := be.AppendUint64(nil, off<<9|block>>43)
		return be.AppendUint64(b, block<<21|count)
	}

	// A good file: a hole, then block 20.
	img := xfsImage(t, nil, xfs.XFS_DINODE_FMT_EXTENTS, 1, 4096+5, extent(1, 20, 1), func(img []byte) { copy(img[20*4096:], "hello") })
	f, err := open(img)
	if err != nil {
		t.Fatal(err)
	}
	r, _, err := f.ReadFile("/f")
	if err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(r); err != nil || string(b) != string(make([]byte, 4096))+"hello" {
		t.Errorf("read %d bytes: %v", len(b), err)
	}

	// Extents of 2 Mi blocks each.
	var fork []byte
	for i := range uint64(9) {
		fork = append(fork, extent(i<<21, 20, 1<<21-1)...)
	}
	img = xfsImage(t, nil, xfs.XFS_DINODE_FMT_EXTENTS, 9, 1<<40, fork, nil)
	within(t, "large extents", func() {
		f, err := open(img)
		if err != nil {
			t.Error(err)
			return
		}
		if _, _, err := f.ReadFile("/f"); err != nil {
			t.Error(err)
		}
	})

	// A B+tree block that points at itself, on every level.
	fork = append([]byte{0, 9, 0, 1}, make([]byte, 152)...) // level 9, one record, (256-100-4)/16 = 9 slots
	be.PutUint64(fork[4+9*8:], 20)
	img = xfsImage(t, nil, xfs.XFS_DINODE_FMT_BTREE, 0, 4096, fork, func(img []byte) {
		b := img[20*4096:]
		be.PutUint32(b, xfs.XFS_BMAP_MAGICa)
		be.PutUint16(b[4:], 1)
		be.PutUint16(b[6:], 200)
		for i := range 200 {
			be.PutUint64(b[24+(4096-24)/16*8+i*8:], 20)
		}
	})
	within(t, "b+tree of itself", func() {
		f, err := open(img)
		if err != nil {
			t.Error(err)
			return
		}
		// A listing does not read where the data of the files is.
		if es, err := f.List("/"); err != nil || len(es) != 1 {
			t.Errorf("list: %v %v", es, err)
		}
		if _, _, err := f.ReadFile("/f"); err == nil || !strings.Contains(err.Error(), "used twice") {
			t.Errorf("read: %v", err)
		}
	})

	// Allocation groups without a size, or more than the volume holds.
	for name, change := range map[string]func(*xfs.SuperBlock){
		"no size":  func(sb *xfs.SuperBlock) { sb.Agblocks, sb.Agcount = 0, 1<<30 },
		"too many": func(sb *xfs.SuperBlock) { sb.Agcount = 1 << 30 },
	} {
		img := xfsImage(t, change, xfs.XFS_DINODE_FMT_EXTENTS, 0, 0, nil, nil)
		within(t, name, func() {
			if _, err := open(img); err == nil || !strings.Contains(err.Error(), "implausible") {
				t.Errorf("%s: %v", name, err)
			}
		})
	}
}

// Many partition entries that all point to one LVM volume with many logical
// volumes: each is read once, and there is a limit (0.84, I3).
func TestVolumesLVMBomb(t *testing.T) {
	le := binary.LittleEndian
	uuid := strings.Repeat("A", 32)
	var text strings.Builder
	text.WriteString("v{extent_size=1 physical_volumes{p{id=\"" + uuid + "\" pe_start=1}} logical_volumes{")
	for i := range 20000 {
		fmt.Fprintf(&text, "l%d{segment_count=1 segment1{start_extent=0 extent_count=1 type=\"striped\" stripe_count=1 stripes=[\"p\",0]}}", i)
	}
	text.WriteString("}}")
	const pv = 1 << 20
	d := make([]byte, pv+8<<20)
	copy(d[512:], "EFI PART")
	le.PutUint64(d[512+72:], 2)
	le.PutUint32(d[512+80:], 1024)
	le.PutUint32(d[512+84:], 128)
	for i := range 1024 {
		e := d[1024+i*128:]
		e[0] = 1
		le.PutUint64(e[32:], pv/512)
		le.PutUint64(e[40:], uint64(len(d)/512-1))
	}
	p := d[pv:]
	copy(p[512:], "LABELONE")
	le.PutUint32(p[512+20:], 32)
	copy(p[512+24:], "LVM2 001")
	copy(p[544:], uuid)
	le.PutUint64(p[544+32+8:], 1)
	le.PutUint64(p[544+32+8+32:], 4096)
	m := p[4096:]
	copy(m[4:], " LVM2 x[5A%r0N*>")
	le.PutUint64(m[32:], 6<<20)
	le.PutUint64(m[40:], 512)
	le.PutUint64(m[48:], uint64(text.Len()))
	copy(m[512:], text.String())
	start := time.Now()
	vols, err := Volumes(bytes.NewReader(d), int64(len(d)))
	if err != nil {
		t.Fatal(err)
	}
	lvs := 0
	for _, v := range vols {
		if strings.HasPrefix(v.ID, "lvm/") {
			lvs++
		}
	}
	if lvs == 0 || len(vols) > maxVolumes+1024 || time.Since(start) > 20*time.Second {
		t.Errorf("%d volumes, %d logical, in %s", len(vols), lvs, time.Since(start))
	}
}
