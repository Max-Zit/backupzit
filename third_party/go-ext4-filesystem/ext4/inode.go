package ext4

import (
	"bytes"
	"encoding/binary"
	"sort"

	"golang.org/x/xerrors"
)

// ExtentHeader is ...
type ExtentHeader struct {
	Magic      uint16 `struc:"uint16,little"`
	Entries    uint16 `struc:"uint16,little"`
	Max        uint16 `struc:"uint16,little"`
	Depth      uint16 `struc:"uint16,little"`
	Generation uint32 `struc:"uint32,little"`
}

// Extent is extent tree leaf nodes
type Extent struct {
	Block   uint32 `struc:"uint32,little"`
	Len     uint16 `struc:"uint16,little"`
	StartHi uint16 `struc:"uint16,little"`
	StartLo uint32 `struc:"uint32,little"`
}

// maxInitExtentLen is the longest initialized extent (EXT_INIT_MAX_LEN in
// the kernel). A length of exactly 32768 is an initialized extent of that
// many blocks; only larger values mark an unwritten extent of Len-32768
// blocks (ext4_ext_is_unwritten, ext4_ext_get_actual_len).
const maxInitExtentLen = 0x8000

// IsUninitialized returns true if this extent is unwritten (allocated but
// not yet written). Reads from such extents should return zeros.
func (e *Extent) IsUninitialized() bool {
	return e.Len > maxInitExtentLen
}

// GetLen returns the actual number of blocks: Len for initialized extents
// (up to 32768), Len-32768 for unwritten ones.
func (e *Extent) GetLen() uint16 {
	if e.Len <= maxInitExtentLen {
		return e.Len
	}
	return e.Len - maxInitExtentLen
}

// DirectoryEntry2 is more or less a flat file that maps an arbitrary byte string
type DirectoryEntry2 struct {
	Inode   uint32 `struc:"uint32,little"`
	RecLen  uint16 `struc:"uint16,little"`
	NameLen uint8  `struc:"uint8,sizeof=Name"`
	Flags   uint8  `struc:"uint8"`
	Name    string `struc:"[]byte"`
}

// Inode is index-node
type Inode struct {
	Mode           uint16   `struc:"uint16,little"`
	UID            uint16   `struc:"uint16,little"`
	SizeLo         uint32   `struc:"uint32,little"`
	Atime          uint32   `struc:"uint32,little"`
	Ctime          uint32   `struc:"uint32,little"`
	Mtime          uint32   `struc:"uint32,little"`
	Dtime          uint32   `struc:"uint32,little"`
	GID            uint16   `struc:"uint16,little"`
	LinksCount     uint16   `struc:"uint16,little"`
	BlocksLo       uint32   `struc:"uint32,little"`
	Flags          uint32   `struc:"uint32,little"`
	Osd1           uint32   `struc:"uint32,little"`
	BlockOrExtents [60]byte `struc:"[60]byte,little"`
	Generation     uint32   `struc:"uint32,little"`
	FileACLLo      uint32   `struc:"uint32,little"`
	SizeHigh       uint32   `struc:"uint32,little"`
	ObsoFaddr      uint32   `struc:"uint32,little"`
	// OSD2 - linux only starts
	BlocksHigh  uint16 `struc:"uint16,little"`
	FileACLHigh uint16 `struc:"uint16,little"`
	UIDHigh     uint16 `struc:"uint16,little"`
	GIDHigh     uint16 `struc:"uint16,little"`
	ChecksumLow uint16 `struc:"uint16,little"`
	Unused      uint16 `struc:"uint16,little"`
	// OSD2 - linux only ends
	ExtraIsize  uint16 `struc:"uint16,little"`
	ChecksumHi  uint16 `struc:"uint16,little"`
	CtimeExtra  uint32 `struc:"uint32,little"`
	MtimeExtra  uint32 `struc:"uint32,little"`
	AtimeExtra  uint32 `struc:"uint32,little"`
	Crtime      uint32 `struc:"uint32,little"`
	CrtimeExtra uint32 `struc:"uint32,little"`
	VersionHi   uint32 `struc:"uint32,little"`
	Projid      uint32 `struc:"uint32,little"`
	// padding
	Reserved [96]uint8 `struc:"[96]uint32,little"`
}

type BlockAddressing struct {
	DirectBlock         [12]uint32 `struc:"[12]uint32,little"`
	SingleIndirectBlock uint32     `struc:"uint32,little"`
	DoubleIndirectBlock uint32     `struc:"uint32,little"`
	TripleIndirectBlock uint32     `struc:"uint32,little"`
}

func (i *Inode) IsDir() bool {
	return (i.Mode & FileTypeMask) == FileTypeDir
}

func (i *Inode) IsRegular() bool {
	return (i.Mode & FileTypeMask) == FileTypeRegular
}

func (i *Inode) IsSocket() bool {
	return (i.Mode & FileTypeMask) == FileTypeSocket
}

func (i *Inode) IsSymlink() bool {
	return (i.Mode & FileTypeMask) == FileTypeSymlink
}

func (i *Inode) IsFifo() bool {
	return (i.Mode & FileTypeMask) == FileTypeFifo
}

func (i *Inode) IsCharDevice() bool {
	return (i.Mode & FileTypeMask) == FileTypeCharDevice
}

func (i *Inode) IsBlockDevice() bool {
	return (i.Mode & FileTypeMask) == FileTypeBlockDevice
}

// UsesExtents
func (i *Inode) UsesExtents() bool {
	return (i.Flags & EXTENTS_FL) != 0
}

// UsesDirectoryHashTree
func (i *Inode) UsesDirectoryHashTree() bool {
	return (i.Flags & INDEX_FL) != 0
}

// GetSize is get inode file size
func (i *Inode) GetSize() int64 {
	return (int64(i.SizeHigh) << 32) | int64(i.SizeLo)
}

// blockRun maps count logical blocks of a file, from block logical on, to
// the disk from byte offset phys on.
type blockRun struct {
	logical, count, phys int64
}

// blockRuns is the block map of a file, sorted by logical block. Blocks that
// are in no run are holes.
type blockRuns []blockRun

// add appends one block, joined to the last run when it continues it.
func (r blockRuns) add(logical, phys, blockSize int64) blockRuns {
	if n := len(r); n > 0 {
		if l := &r[n-1]; l.logical+l.count == logical && l.phys+l.count*blockSize == phys {
			l.count++
			return r
		}
	}
	return append(r, blockRun{logical: logical, count: 1, phys: phys})
}

// find returns the byte offset of a logical block, false for a hole.
func (r blockRuns) find(logical, blockSize int64) (int64, bool) {
	i := sort.Search(len(r), func(i int) bool { return r[i].logical > logical }) - 1
	if i < 0 || logical-r[i].logical >= r[i].count {
		return 0, false
	}
	return r[i].phys + (logical-r[i].logical)*blockSize, true
}

// indirectRuns reads the block map of an inode without extents: twelve
// direct blocks, then blocks of pointers up to three levels deep. Nothing is
// allocated for the size the inode states (a crafted one can state
// exabytes), only for the pointers on the disk, and each block of pointers
// is read once: a real file never uses one twice.
func (i *Inode) indirectRuns(ext4 *FileSystem) (blockRuns, error) {
	blockSize := ext4.sb.GetBlockSize()
	size := i.GetSize()
	if size < 0 {
		return nil, xerrors.Errorf("invalid inode size %d", size)
	}
	if size == 0 {
		return nil, nil
	}
	total := (size-1)/blockSize + 1

	addresses := BlockAddressing{}
	err := binary.Read(bytes.NewReader(i.BlockOrExtents[:]), binary.LittleEndian, &addresses)
	if err != nil {
		return nil, xerrors.Errorf("failed to read block addressing: %w", err)
	}

	var runs blockRuns
	for j, addr := range addresses.DirectBlock {
		if addr != 0 && int64(j) < total {
			runs = runs.add(int64(j), int64(addr)*blockSize, blockSize)
		}
	}

	entries := blockSize / 4
	seen := map[uint32]bool{}
	// walk reads the pointer block at addr, which maps the blocks from first
	// on; each of its pointers covers span blocks (1: data blocks).
	var walk func(addr uint32, first, span int64) error
	walk = func(addr uint32, first, span int64) error {
		if addr == 0 || first >= total {
			return nil
		}
		if seen[addr] {
			return xerrors.Errorf("indirect block %#x is used twice", addr)
		}
		seen[addr] = true
		buf := make([]byte, blockSize)
		if _, err := ext4.r.ReadAt(buf, int64(addr)*blockSize); err != nil {
			return xerrors.Errorf("failed to read indirect block at %#x: %w", addr, err)
		}
		for j := int64(0); j < entries && first+j*span < total; j++ {
			p := binary.LittleEndian.Uint32(buf[j*4:])
			if p == 0 {
				continue
			}
			if span == 1 {
				runs = runs.add(first+j, int64(p)*blockSize, blockSize)
			} else if err := walk(p, first+j*span, span/entries); err != nil {
				return err
			}
		}
		return nil
	}
	first := int64(len(addresses.DirectBlock))
	if err := walk(addresses.SingleIndirectBlock, first, 1); err != nil {
		return nil, err
	}
	first += entries
	if err := walk(addresses.DoubleIndirectBlock, first, entries); err != nil {
		return nil, err
	}
	first += entries * entries
	if err := walk(addresses.TripleIndirectBlock, first, entries*entries); err != nil {
		return nil, err
	}
	return runs, nil
}

// DxRootInfo holds the hash tree root metadata, located at offset 0x18 in the
// root directory block (immediately after the dot and dotdot fake dirents).
type DxRootInfo struct {
	ReservedZero   uint32 `struc:"uint32,little"`
	HashVersion    uint8  `struc:"uint8"`
	InfoLength     uint8  `struc:"uint8"`
	IndirectLevels uint8  `struc:"uint8"`
	UnusedFlags    uint8  `struc:"uint8"`
}

// DxCountLimit is the count/limit header at the start of a dx_entry array.
// It reinterprets the first dx_entry: the first 2 bytes are limit, the next 2
// are count, followed by the block number for the leftmost subtree.
type DxCountLimit struct {
	Limit uint16 `struc:"uint16,little"`
	Count uint16 `struc:"uint16,little"`
}

// ExtentInternal
type ExtentInternal struct {
	Block    uint32 `struc:"uint32,little"`
	LeafLow  uint32 `struc:"uint32,little"`
	LeafHigh uint16 `struc:"uint16,little"`
	Unused   uint16 `struc:"uint16,little"`
}

// DirectoryEntryCsum is not use
type DirectoryEntryCsum struct {
	FakeInodeZero uint32 `struc:"uint32,little"`
	RecLen        uint16 `struc:"uint16,little"`
	FakeNameLen   uint8  `struc:"uint8"`
	FakeFileType  uint8  `struc:"uint8"`
	Checksum      uint32 `struc:"uint32,little"`
}

// MoveExtent is not use
type MoveExtent struct {
	Reserved   uint32 `struc:"uint32,little"`
	DonorFd    uint32 `struc:"uint32,little"`
	OrigStart  uint64 `struc:"uint64,little"`
	DonorStart uint64 `struc:"uint64,little"`
	Len        uint64 `struc:"uint64,little"`
	MovedLen   uint64 `struc:"uint64,little"`
}
