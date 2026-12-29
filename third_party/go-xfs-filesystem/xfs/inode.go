package xfs

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"io"
	"math"
	"sort"

	"golang.org/x/xerrors"

	"github.com/masahiro331/go-xfs-filesystem/log"
)

var (
	XFS_DIR2_SPACE_SIZE  = int64(1) << (32 + XFS_DIR2_DATA_ALIGN_LOG)
	XFS_DIR2_DATA_OFFSET = XFS_DIR2_DATA_SPACE * XFS_DIR2_SPACE_SIZE
	XFS_DIR2_LEAF_OFFSET = XFS_DIR2_LEAF_SPACE * XFS_DIR2_SPACE_SIZE
	XFS_DIR2_FREE_OFFSET = XFS_DIR2_FREE_SPACE * XFS_DIR2_SPACE_SIZE
)

type Inode struct {
	inodeCore InodeCore
	// Device
	device *Device

	// S_IFDIR
	directoryLocal   *DirectoryLocal
	directoryExtents *DirectoryExtents
	directoryBtree   *Btree

	// S_IFREG
	regularExtent *RegularExtent
	regularBtree  *Btree

	// S_IFLNK
	symlinkString *SymlinkString
}

type RegularExtent struct {
	bmbtRecs []BmbtRec
}

type DirectoryExtents struct {
	bmbtRecs []BmbtRec
}

type Btree struct {
	bmbrBlock BmbrBlock
	bmbtRecs  []BmbtRec
}

type DirectoryLocal struct {
	dir2SfHdr Dir2SfHdr
	entries   []Dir2SfEntry
}

// https://github.com/torvalds/linux/blob/d2b6f8a179194de0ffc4886ffc2c4358d86047b8/fs/xfs/libxfs/xfs_format.h#L1787
type BmbtRec struct {
	L0 uint64
	L1 uint64
}

// https://github.com/torvalds/linux/blob/5bfc75d92efd494db37f5c4c173d3639d4772966/fs/xfs/libxfs/xfs_types.h#L162
type BmbtIrec struct {
	StartOff   uint64
	StartBlock uint64
	BlockCount uint64
	State      uint8
}

// https://github.com/torvalds/linux/blob/d2b6f8a179194de0ffc4886ffc2c4358d86047b8/fs/xfs/libxfs/xfs_format.h#L1761
type BmbrBlock struct {
	Level   uint16
	Numrecs uint16
	keys    []BmbtKey
	ptrs    []BmbtPtr
}

// BtreeBlockV4 is the V4 (non-CRC) long format B+tree block header (24 bytes).
// https://github.com/torvalds/linux/blob/d2b6f8a179194de0ffc4886ffc2c4358d86047b8/fs/xfs/libxfs/xfs_format.h#L1843
type BtreeBlockV4 struct {
	Magic      uint32
	Level      uint16
	Numrecs    uint16
	BbLeftsib  int64
	BbRightsib int64
}

// BtreeBlockV5Ext is the V5 (CRC) long format extension (48 bytes).
// https://github.com/torvalds/linux/blob/d2b6f8a179194de0ffc4886ffc2c4358d86047b8/fs/xfs/libxfs/xfs_format.h#L1855
type BtreeBlockV5Ext struct {
	BbBlockNo uint64
	BbLsn     uint64
	UUID      [16]byte
	BbOwner   uint64
	CRC       uint32
	Padding   int32
}

// BtreeBlock is the V5 (CRC) long format B+tree block header (72 bytes).
// https://github.com/torvalds/linux/blob/d2b6f8a179194de0ffc4886ffc2c4358d86047b8/fs/xfs/libxfs/xfs_format.h#L1868
type BtreeBlock struct {
	BtreeBlockV4
	BtreeBlockV5Ext
}

// https://github.com/torvalds/linux/blob/d2b6f8a179194de0ffc4886ffc2c4358d86047b8/fs/xfs/libxfs/xfs_format.h#L1821
type BmbtKey uint64

type BmbtPtr uint64

// https://github.com/torvalds/linux/blob/5bfc75d92efd494db37f5c4c173d3639d4772966/fs/xfs/libxfs/xfs_da_format.h#L203-L207
// Parent inode is 4 bytes when i8count == 0, 8 bytes when i8count > 0.
type Dir2SfHdr struct {
	Count   uint8
	I8Count uint8
	Parent  uint64
}

type Dir2BlockTail struct {
	Count uint32
	Stale uint32
}

// https://github.com/torvalds/linux/blob/5bfc75d92efd494db37f5c4c173d3639d4772966/fs/xfs/libxfs/xfs_da_format.h#L320-L324
type Dir3DataHdr struct {
	Dir3BlkHdr
	Frees   [XFS_DIR2_DATA_FD_COUNT]Dir2DataFree
	Padding uint32
}

// https://github.com/torvalds/linux/blob/5bfc75d92efd494db37f5c4c173d3639d4772966/fs/xfs/libxfs/xfs_da_format.h#L311-L318
type Dir3BlkHdr struct {
	Magic    uint32
	CRC      uint32
	BlockNo  uint64
	Lsn      uint64
	MetaUUID [16]byte
	Owner    uint64
}

type Dir2DataFree struct {
	Offset uint16
	Length uint16
}

// https://github.com/torvalds/linux/blob/5bfc75d92efd494db37f5c4c173d3639d4772966/fs/xfs/libxfs/xfs_da_format.h#L209-L220
type Dir2SfEntry struct {
	Namelen   uint8
	Offset    [2]uint8
	EntryName string
	Filetype  uint8
	Inumber   uint64
	Inumber32 uint32
}

type Device struct{}

type SymlinkString struct {
	Name string
}

// InodeCoreBase is the 100-byte on-disk inode header shared by V1, V2, and V3 inodes:
// 96-byte di_core + 4-byte di_next_unlinked.
type InodeCoreBase struct {
	Magic        uint16
	Mode         uint16
	Version      uint8
	Format       uint8
	OnLink       uint16
	UID          uint32
	GID          uint32
	NLink        uint32
	ProjId       uint16
	Padding      [8]byte
	Flushiter    uint16
	Atime        uint64
	Mtime        uint64
	Ctime        uint64
	Size         uint64
	Nblocks      uint64
	Extsize      uint32
	Nextents     uint32
	Anextents    uint16
	Forkoff      uint8
	Aformat      uint8
	Dmevmask     uint32
	Dmstate      uint16
	Flags        uint16
	Gen          uint32
	NextUnlinked uint32
}

// InodeCoreV3Ext is the 76-byte V3 extension (CRC, timestamps, UUID, etc.).
type InodeCoreV3Ext struct {
	CRC         uint32
	Changecount uint64
	Lsn         uint64
	Flags2      uint64
	Cowextsize  uint32
	Padding2    [12]byte
	Crtime      uint64
	Ino         uint64
	MetaUUID    [16]byte
}

// InodeCore represents the full inode core header.
// For V3 inodes this is 176 bytes (base + v3ext).
// For V1/V2 inodes only the base (100 bytes) is populated.
type InodeCore struct {
	InodeCoreBase
	InodeCoreV3Ext
}

type InobtRec struct {
	Startino  uint32
	Freecount uint32
	Free      uint64
}

// TODO: Use Holemask(), InoCount(), InoFreecount() together with HasSparseInodes()
// to skip hole slots when walking the inode B+tree on sparse-inode filesystems.

// Holemask returns the sparse inode holemask from ir_holemask (bits 31:16 of Freecount).
// Freecount is read via binary.BigEndian, so host-order bit shifts match the on-disk layout.
// Each bit represents 4 inodes; 1 = hole (no inode allocated).
func (r InobtRec) Holemask() uint16 {
	return uint16(r.Freecount >> 16)
}

// InoCount returns the number of valid inodes in this chunk (bits 15:8 of Freecount).
func (r InobtRec) InoCount() uint8 {
	return uint8(r.Freecount >> 8)
}

// InoFreecount returns the number of free inodes in this chunk (bits 7:0 of Freecount).
func (r InobtRec) InoFreecount() uint8 {
	return uint8(r.Freecount)
}

func (xfs *FileSystem) inodeFormatDevice(inode Inode) Inode {
	inode.device = &Device{}
	return inode
}

func (xfs *FileSystem) inodeFormatLocal(r io.Reader, inode Inode) (Inode, error) {
	if inode.inodeCore.IsDir() {
		inode.directoryLocal = &DirectoryLocal{}
		hdr := &inode.directoryLocal.dir2SfHdr
		if err := binary.Read(r, binary.BigEndian, &hdr.Count); err != nil {
			return Inode{}, xerrors.Errorf("failed to read dir2 sf hdr count: %w", err)
		}
		if err := binary.Read(r, binary.BigEndian, &hdr.I8Count); err != nil {
			return Inode{}, xerrors.Errorf("failed to read dir2 sf hdr i8count: %w", err)
		}
		isI8count := hdr.I8Count != 0
		if isI8count {
			if err := binary.Read(r, binary.BigEndian, &hdr.Parent); err != nil {
				return Inode{}, xerrors.Errorf("failed to read dir2 sf hdr parent (8 bytes): %w", err)
			}
		} else {
			var parent32 uint32
			if err := binary.Read(r, binary.BigEndian, &parent32); err != nil {
				return Inode{}, xerrors.Errorf("failed to read dir2 sf hdr parent (4 bytes): %w", err)
			}
			hdr.Parent = uint64(parent32)
		}
		hasFtype := xfs.PrimaryAG.SuperBlock.HasFtype()
		for i := 0; i < int(inode.directoryLocal.dir2SfHdr.Count); i++ {
			entry, err := parseEntry(r, isI8count, hasFtype)
			if err != nil {
				return Inode{}, xerrors.Errorf("failed to parse entries[%d]: %w", i, err)
			}
			inode.directoryLocal.entries = append(inode.directoryLocal.entries, *entry)
		}
	} else if inode.inodeCore.IsSymlink() {
		// The target lies in the inode; a crafted size must not decide how
		// much memory is allocated.
		if inode.inodeCore.Size > maxInodeSize {
			return Inode{}, xerrors.Errorf("symbolic link target of %d bytes in an inode", inode.inodeCore.Size)
		}
		inode.symlinkString = &SymlinkString{}
		buf := make([]byte, inode.inodeCore.Size)
		n, err := r.Read(buf)
		if err != nil {
			return Inode{}, xerrors.Errorf("failed to read XFS_DINODE_FMT_LOCAL symlink error: %w", err)
		}
		if uint64(n) != inode.inodeCore.Size {
			return Inode{}, xerrors.Errorf(ErrReadSizeFormat, n, inode.inodeCore.Size)
		}
		inode.symlinkString.Name = string(buf)
	} else {
		log.Logger.Warnf("unexpected file type %#o for local format inode %d", inode.inodeCore.Mode&0xF000, inode.inodeCore.Ino)
	}
	return inode, nil
}

func (xfs *FileSystem) parseBmbtRecs(r io.Reader, count uint32) ([]BmbtRec, error) {
	var bmbtRecs []BmbtRec
	for i := uint32(0); i < count; i++ {
		var bmbtRec BmbtRec
		if err := binary.Read(r, binary.BigEndian, &bmbtRec); err != nil {
			return nil, xerrors.Errorf("read xfs_bmbt_irec error: %w", err)
		}
		bmbtRecs = append(bmbtRecs, bmbtRec)
	}
	return bmbtRecs, nil
}

func (xfs *FileSystem) inodeFormatExtents(r io.Reader, inode Inode) (Inode, error) {
	var err error
	if inode.inodeCore.IsDir() {
		inode.directoryExtents = &DirectoryExtents{}
		inode.directoryExtents.bmbtRecs, err = xfs.parseBmbtRecs(r, inode.inodeCore.Nextents)
		if err != nil {
			return Inode{}, xerrors.Errorf("failed to parse directory bmbt recs: %w", err)
		}
	} else if inode.inodeCore.IsRegular() {
		inode.regularExtent = &RegularExtent{}
		inode.regularExtent.bmbtRecs, err = xfs.parseBmbtRecs(r, inode.inodeCore.Nextents)
		if err != nil {
			return Inode{}, xerrors.Errorf("failed to parse regular bmbt recs: %w", err)
		}
	} else if inode.inodeCore.IsSymlink() {
		log.Logger.Warn("not support XFS_DINODE_FMT_EXTENTS isSymlink")
	} else {
		log.Logger.Debugf("unexpected file type %#o for extents format inode %d", inode.inodeCore.Mode&0xF000, inode.inodeCore.Ino)
	}

	return inode, nil
}

// maxExtents bounds the extents of one file.
const maxExtents = 16 << 20

// maxBtreeLevel is a sanity limit to guard against corrupted images.
const maxBtreeLevel = 64

// btreeBlocks are the blocks of one B+tree read so far. A real tree names
// each block once; a crafted one can point at the same block again and
// again, and its pointers would multiply with every level.
type btreeBlocks map[BmbtPtr]bool

func (b btreeBlocks) use(ptr BmbtPtr) error {
	if b[ptr] {
		return xerrors.Errorf("b+tree block %d is used twice", ptr)
	}
	b[ptr] = true
	return nil
}

func (xfs *FileSystem) walkBtree(level uint16, ptrs []BmbtPtr, seen btreeBlocks) (uint16, []BmbtPtr, error) {
	if level > maxBtreeLevel {
		return 0, nil, xerrors.Errorf("B+tree level too deep: %d", level)
	}
	if level == 1 {
		return level, ptrs, nil
	}

	var retPtrs []BmbtPtr
	for _, ptr := range ptrs {
		if err := seen.use(ptr); err != nil {
			return 0, nil, err
		}
		_, nodePtrs, err := xfs.parseBtreeNode(int64(ptr))
		if err != nil {
			return 0, nil, xerrors.Errorf("parse btree node (ptr: %d) error: %w", ptr, err)
		}
		if len(retPtrs)+len(nodePtrs) > maxExtents/8 { // each names a block of many extents
			return 0, nil, xerrors.Errorf("more than %d extent blocks", maxExtents/8)
		}
		retPtrs = append(retPtrs, nodePtrs...)
	}
	level--
	return xfs.walkBtree(level, retPtrs, seen)
}

func (xfs *FileSystem) parseMultiLevelBtree(level uint16, ptrs []BmbtPtr) ([]BmbtRec, error) {
	seen := btreeBlocks{}
	_, leafPtrs, err := xfs.walkBtree(level, ptrs, seen)
	if err != nil {
		return nil, xerrors.Errorf("walk Btree error: %w", err)
	}
	return xfs.parseSingleLevelBtree(leafPtrs, seen)
}

func (xfs *FileSystem) parseSingleLevelBtree(ptrs []BmbtPtr, seen btreeBlocks) ([]BmbtRec, error) {
	var ret []BmbtRec
	for _, ptr := range ptrs {
		if err := seen.use(ptr); err != nil {
			return nil, err
		}
		recs, err := xfs.parseBtreeLeafNode(int64(ptr))
		if err != nil {
			return nil, xerrors.Errorf("parse btree leaf node(ptr: %d) error: %w", ptr, err)
		}

		if len(ret)+len(recs) > maxExtents {
			return nil, xerrors.Errorf("more than %d extents", maxExtents)
		}
		ret = append(ret, recs...)
	}
	return ret, nil
}

func (xfs *FileSystem) parseBmbtKeyPtr(r io.Reader, numrecs uint16, maxrecs int) ([]BmbtKey, []BmbtPtr, error) {
	// parse bmbt keys
	var keys []BmbtKey
	for i := uint16(0); i < numrecs; i++ {
		var key BmbtKey
		if err := binary.Read(r, binary.BigEndian, &key); err != nil {
			return nil, nil, xerrors.Errorf("failed to read regular bmbt key: %w", err)
		}
		keys = append(keys, key)
	}

	// Skip tail keys padding between keys[] and ptrs[] arrays.
	// The on-disk layout is: keys[maxrecs] + ptrs[maxrecs], so we must skip
	// (maxrecs - numrecs) unused key slots to reach the pointer array.
	if int(numrecs) > maxrecs {
		return nil, nil, xerrors.Errorf("numrecs (%d) exceeds maxrecs (%d)", numrecs, maxrecs)
	}
	tailKeysCount := maxrecs - int(numrecs)
	if tailKeysCount > 0 {
		tailBuf := make([]byte, 8*tailKeysCount)
		if _, err := io.ReadFull(r, tailBuf); err != nil {
			return nil, nil, xerrors.Errorf("failed to read tail key buf: %w", err)
		}
	}

	// parse bmbt ptr
	var ptrs []BmbtPtr
	for i := uint16(0); i < numrecs; i++ {
		var ptr BmbtPtr
		if err := binary.Read(r, binary.BigEndian, &ptr); err != nil {
			return nil, nil, xerrors.Errorf("failed to read regular bmbt ptr: %w", err)
		}
		ptrs = append(ptrs, ptr)
	}
	return keys, ptrs, nil
}

func (xfs *FileSystem) parseBmbrBlock(r io.Reader, inode Inode) (*BmbrBlock, error) {
	var bmbrBlock BmbrBlock
	var err error
	if err := binary.Read(r, binary.BigEndian, &bmbrBlock.Level); err != nil {
		return nil, xerrors.Errorf("binary read bmbr block level error: %w", err)
	}
	if err := binary.Read(r, binary.BigEndian, &bmbrBlock.Numrecs); err != nil {
		return nil, xerrors.Errorf("binary read bmbr block numerecs error: %w", err)
	}

	// BMBR root maxrecs: layout is bmdr_header (4 bytes) + keys[maxrecs] (8 each) + ptrs[maxrecs] (8 each)
	dataForkSize := xfs.DataForkSize(inode.inodeCore.Forkoff, inode.inodeCore.Version)
	bmbrMaxrecs := (dataForkSize - 4) / 16
	if bmbrMaxrecs <= 0 {
		return nil, xerrors.Errorf("data fork too small for BMBR: size=%d", dataForkSize)
	}
	bmbrBlock.keys, bmbrBlock.ptrs, err = xfs.parseBmbtKeyPtr(r, bmbrBlock.Numrecs, bmbrMaxrecs)
	if err != nil {
		return nil, xerrors.Errorf("parse bmbr key-ptr error: %w", err)
	}
	return &bmbrBlock, nil
}

func (xfs *FileSystem) inodeFormatBtree(r io.Reader, inode Inode) (Inode, error) {
	bmbrBlock, err := xfs.parseBmbrBlock(r, inode)
	if err != nil {
		return Inode{}, xerrors.Errorf("parse bmbr block error: %w", err)
	}
	btree := &Btree{
		bmbrBlock: *bmbrBlock,
	}
	if bmbrBlock.Level == 1 {
		btree.bmbtRecs, err = xfs.parseSingleLevelBtree(
			bmbrBlock.ptrs,
			btreeBlocks{},
		)
		if err != nil {
			return Inode{}, xerrors.Errorf("parse single level btree error: %w", err)
		}
	} else if bmbrBlock.Level > 1 {
		btree.bmbtRecs, err = xfs.parseMultiLevelBtree(
			bmbrBlock.Level,
			bmbrBlock.ptrs,
		)
		if err != nil {
			return Inode{}, xerrors.Errorf("parse multi level btree error: %w", err)
		}
	}
	if inode.inodeCore.IsRegular() {
		inode.regularBtree = btree
	}
	if inode.inodeCore.IsDir() {
		inode.directoryBtree = btree
	}

	return inode, nil
}

// parseInodeCore reads an inode without the extents of its data.
func (xfs *FileSystem) parseInodeCore(ino uint64) (*Inode, error) {
	if c, ok := xfs.cache.Get(inodeCacheKey(ino)); ok {
		if i, ok := c.(Inode); ok {
			return &i, nil
		}
	}
	inode, _, _, err := xfs.readInodeCore(ino)
	if err != nil {
		return nil, err
	}
	return &inode, nil
}

// readInodeCore reads the core of an inode; r continues behind it in buf, the
// inode on the disk.
func (xfs *FileSystem) readInodeCore(ino uint64) (inode Inode, r *bytes.Reader, buf []byte, err error) {
	buf, err = xfs.readInode(ino)
	if err != nil {
		return Inode{}, nil, nil, xerrors.Errorf("failed to read inode: %w", err)
	}
	r = bytes.NewReader(buf)

	// Stage 1: Read the base 100-byte inode header (di_core + di_next_unlinked, common to V1/V2/V3)
	if err := binary.Read(r, binary.BigEndian, &inode.inodeCore.InodeCoreBase); err != nil {
		return Inode{}, nil, nil, xerrors.Errorf("failed to read InodeCoreBase: %w", err)
	}

	if inode.inodeCore.Magic != XFS_DINODE_MAGIC {
		return Inode{}, nil, nil, xerrors.Errorf("invalid magic byte error")
	}

	if !inode.inodeCore.isSupported() {
		return Inode{}, nil, nil, xerrors.Errorf("not support inode version %d", inode.inodeCore.Version)
	}

	if inode.inodeCore.Version == 3 {
		// Stage 2: Read V3 extension (76 bytes)
		if err := binary.Read(r, binary.BigEndian, &inode.inodeCore.InodeCoreV3Ext); err != nil {
			return Inode{}, nil, nil, xerrors.Errorf("failed to read InodeCoreV3Ext: %w", err)
		}

		// XFS_DIFLAG2_NREXT64 relocates the data-fork extent counter to
		// di_big_nextents (uint64 at offset 24); offset 76 then holds
		// di_big_anextents. See xfs_dinode_has_large_extent_counts().
		if inode.inodeCore.Flags2&XFS_DIFLAG2_NREXT64 != 0 {
			bigNextents := binary.BigEndian.Uint64(buf[24:32])
			if bigNextents > math.MaxUint32 {
				return Inode{}, nil, nil, xerrors.Errorf("data fork extent count %d exceeds uint32 (NREXT64)", bigNextents)
			}
			bigAnextents := inode.inodeCore.Nextents
			if bigAnextents > math.MaxUint16 {
				log.Logger.Warnf("attr fork extent count %d truncated to uint16 (NREXT64)", bigAnextents)
			}
			inode.inodeCore.Anextents = uint16(bigAnextents)
			inode.inodeCore.Nextents = uint32(bigNextents)
		}
	} else {
		// V1/V2: Promote OnLink to NLink, set Ino from argument
		if inode.inodeCore.Version == 1 {
			inode.inodeCore.NLink = uint32(inode.inodeCore.OnLink)
		}
		inode.inodeCore.Ino = ino
	}
	return inode, r, buf, nil
}

func (xfs *FileSystem) ParseInode(ino uint64) (*Inode, error) {
	c, ok := xfs.cache.Get(inodeCacheKey(ino))
	if ok {
		i := c.(Inode)
		if ok {
			return &i, nil
		}
	}

	inode, r, buf, err := xfs.readInodeCore(ino)
	if err != nil {
		return nil, err
	}

	// A free inode keeps a stale data fork, which says nothing about any file.
	// Logging here, before the inode is cached, keeps the message to once per
	// inode when a cache is in use, although directories are listed again on
	// every path lookup.
	if inode.inodeCore.isFree() {
		log.Logger.Debugf("inode %d is free; its data fork is not parsed", ino)
		xfs.cache.Add(inodeCacheKey(ino), inode)
		return &inode, nil
	}

	switch inode.inodeCore.Format {
	case XFS_DINODE_FMT_DEV:
		inode = xfs.inodeFormatDevice(inode)
	case XFS_DINODE_FMT_LOCAL:
		inode, err = xfs.inodeFormatLocal(r, inode)
		if err != nil {
			log.Logger.Debug("\n", hex.Dump(buf))
			return nil, xerrors.Errorf("parse inode format local: %w", err)
		}
	case XFS_DINODE_FMT_EXTENTS:
		inode, err = xfs.inodeFormatExtents(r, inode)
		if err != nil {
			log.Logger.Debug("\n", hex.Dump(buf))
			return nil, xerrors.Errorf("parse inode format extents: %w", err)
		}
	case XFS_DINODE_FMT_BTREE:
		inode, err = xfs.inodeFormatBtree(r, inode)
		if err != nil {
			log.Logger.Debug("\n", hex.Dump(buf))
			return nil, xerrors.Errorf("parse inode format btree: %w", err)
		}
	case XFS_DINODE_FMT_UUID:
		log.Logger.Warn("not support XFS_DINODE_FMT_UUID")
	case XFS_DINODE_FMT_RMAP:
		log.Logger.Warn("not support XFS_DINODE_FMT_RMAP")
	default:
		log.Logger.Warnf("not support inode format(%d)", inode.inodeCore.Format)
	}

	// TODO: support extend attribute fork , see. Chapter 19 Extended Attributes
	// if inode.inodeCore.Forkoff != 0 {
	// 	panic("has extend attribute fork")
	// }

	xfs.cache.Add(inodeCacheKey(ino), inode)
	return &inode, nil
}

// parseBtreeBlock reads a V4 or V5 long format B+tree block header.
// It returns the parsed block and the on-disk header size in bytes.
func (xfs *FileSystem) parseBtreeBlock(r io.Reader) (*BtreeBlock, int, error) {
	// Read the V4 base header first (24 bytes) to inspect magic.
	var v4 BtreeBlockV4
	if err := binary.Read(r, binary.BigEndian, &v4); err != nil {
		return nil, 0, xerrors.Errorf("failed to read b+tree block: %w", err)
	}

	btreeBlock := &BtreeBlock{BtreeBlockV4: v4}

	switch v4.Magic {
	case XFS_BMAP_CRC_MAGIC:
		// V5: read the remaining 48 bytes (72 - 24) in one call.
		if err := binary.Read(r, binary.BigEndian, &btreeBlock.BtreeBlockV5Ext); err != nil {
			return nil, 0, xerrors.Errorf("failed to read V5 b+tree block extension: %w", err)
		}
		return btreeBlock, binary.Size(BtreeBlock{}), nil
	case XFS_BMAP_MAGICa:
		// V4: header is complete (24 bytes).
		return btreeBlock, binary.Size(BtreeBlockV4{}), nil
	default:
		return nil, 0, xerrors.Errorf("unsupported block header magic: 0x%x", v4.Magic)
	}
}

func (xfs *FileSystem) parseBtreeNode(blockNumber int64) ([]BmbtKey, []BmbtPtr, error) {
	physicalBlockOffset := xfs.PrimaryAG.SuperBlock.BlockToPhysicalOffset(uint64(blockNumber))
	b, err := xfs.readBlockAt(physicalBlockOffset)
	if err != nil {
		return nil, nil, xerrors.Errorf("failed to read block: %w", err)
	}

	r := bytes.NewReader(b)
	btreeBlock, headerSize, err := xfs.parseBtreeBlock(r)
	if err != nil {
		return nil, nil, xerrors.Errorf("parse btree node (offset: %d) error: %w", blockNumber, err)
	}

	// Intermediate/leaf node maxrecs: layout is header + keys[maxrecs] (8 each) + ptrs[maxrecs] (8 each)
	nodeMaxrecs := (int(xfs.PrimaryAG.SuperBlock.BlockSize) - headerSize) / 16
	keys, ptrs, err := xfs.parseBmbtKeyPtr(r, btreeBlock.Numrecs, nodeMaxrecs)
	if err != nil {
		return nil, nil, xerrors.Errorf("parse bmbr key-ptr error: %w", err)
	}
	return keys, ptrs, nil
}

func (xfs *FileSystem) parseBtreeLeafNode(blockNumber int64) ([]BmbtRec, error) {
	physicalBlockOffset := xfs.PrimaryAG.SuperBlock.BlockToPhysicalOffset(uint64(blockNumber))
	b, err := xfs.readBlockAt(physicalBlockOffset)
	if err != nil {
		return nil, xerrors.Errorf("failed to read block: %w", err)
	}

	r := bytes.NewReader(b)
	btreeBlock, _, err := xfs.parseBtreeBlock(r)
	if err != nil {
		return nil, xerrors.Errorf("parse btree node (offset: %d) error: %w", blockNumber*int64(xfs.PrimaryAG.SuperBlock.BlockSize), err)
	}

	if btreeBlock.Level > 1 {
		return nil, xerrors.Errorf("unsupported deep b+tree level: %d", btreeBlock.Level)
	}

	recs := []BmbtRec{}
	for i := uint16(0); i < btreeBlock.Numrecs; i++ {
		var bmbtRec BmbtRec
		if err := binary.Read(r, binary.BigEndian, &bmbtRec); err != nil {
			return nil, xerrors.Errorf("failed to read extents xfs_bmbt_irec: %w", err)
		}
		recs = append(recs, bmbtRec)
	}
	return recs, nil
}

// https://github.com/torvalds/linux/blob/d2b6f8a179194de0ffc4886ffc2c4358d86047b8/fs/xfs/libxfs/xfs_bmap_btree.c#L316
func BmbrMaxRecs(blocklen int) int {
	return blocklen / 16
}

// https://github.com/torvalds/linux/blob/d2b6f8a179194de0ffc4886ffc2c4358d86047b8/fs/xfs/libxfs/xfs_format.h#L1077-L1078
func (xfs *FileSystem) DataForkSize(forkoff uint8, version uint8) int {
	if forkoff > 0 {
		return int(forkoff) << 3
	}
	coreSize := INODEV1V2_SIZE
	if version == 3 {
		coreSize = INODEV3_SIZE
	}
	return int(xfs.PrimaryAG.SuperBlock.Inodesize) - coreSize
}

func (i *Inode) AttributeOffset() uint32 {
	coreSize := uint32(INODEV3_SIZE)
	if i.inodeCore.Version < 3 {
		coreSize = uint32(INODEV1V2_SIZE)
	}
	return uint32(i.inodeCore.Forkoff)*8 + coreSize
}

// Dir2DataHdr is the V4 directory data block header (16 bytes: magic + frees[3] + no padding).
// https://github.com/torvalds/linux/blob/5bfc75d92efd494db37f5c4c173d3639d4772966/fs/xfs/libxfs/xfs_da_format.h#L295-L298
type Dir2DataHdr struct {
	Magic uint32
	Frees [XFS_DIR2_DATA_FD_COUNT]Dir2DataFree
}

// eachBlockEntry calls add for the entries of one directory block: a data
// block, or the only block of a small directory, which ends with the hash
// index of its entries.
func (xfs *FileSystem) eachBlockEntry(block []byte, add func(name string, number uint64) error) error {
	be := binary.BigEndian
	var header int
	magic := be.Uint32(block)
	switch magic {
	case XFS_DIR3_DATA_MAGIC, XFS_DIR3_BLOCK_MAGIC:
		header = binary.Size(Dir3DataHdr{})
	case XFS_DIR2_DATA_MAGIC, XFS_DIR2_BLOCK_MAGIC:
		header = binary.Size(Dir2DataHdr{})
	default:
		return xerrors.Errorf("unknown directory magic: 0x%x", magic)
	}
	if magic == XFS_DIR3_BLOCK_MAGIC || magic == XFS_DIR2_BLOCK_MAGIC {
		tail := len(block) - binary.Size(Dir2BlockTail{})
		end := int64(tail) - int64(be.Uint32(block[tail:]))*LEAF_ENTRY_SIZE
		if end < int64(header) {
			return xerrors.Errorf("failed to calculate data end offset: %d", end)
		}
		block = block[:end]
	}

	filetypeSize := 0
	if xfs.PrimaryAG.SuperBlock.HasFtype() {
		filetypeSize = 1
	}
	for b := block[header:]; len(b) > 0; {
		if len(b) < 8 {
			return xerrors.Errorf("directory entry of %d bytes", len(b))
		}
		if be.Uint16(b) == XFS_DIR2_DATA_FREE_TAG {
			n := int(be.Uint16(b[2:]))
			if n < 8 || n > len(b) {
				return xerrors.Errorf("unused directory space of %d bytes", n)
			}
			b = b[n:]
			continue
		}
		if len(b) < 16 {
			return xerrors.Errorf("directory entry of %d bytes", len(b))
		}
		// Inode number, length of the name, name, file type (with the ftype
		// feature), tag; aligned to 8 bytes.
		n := int(b[8])
		size := (8 + 1 + n + filetypeSize + 2 + 7) &^ 7
		if size > len(b) {
			return xerrors.Errorf("directory entry of %d bytes in the last %d of the block", size, len(b))
		}
		if err := add(string(b[9:9+n]), be.Uint64(b)); err != nil {
			return err
		}
		b = b[size:]
	}
	return nil
}

// maxDirBytes bounds the data blocks of one directory.
const maxDirBytes = 4 << 30

// eachDirBlock calls fn for each block of a directory, which may span several
// blocks of the filesystem and several extents. The buffer is used again.
func (xfs *FileSystem) eachDirBlock(recs []BmbtRec, fn func(block []byte) error) error {
	sb := &xfs.PrimaryAG.SuperBlock
	blockSize := int64(sb.BlockSize)
	if blockSize < minBlockSize {
		return xerrors.Errorf("invalid block size: %d", blockSize)
	}
	/*
		Skip Leaf and Free node.
		The "leaf" block has a special offset defined by XFS_DIR2_LEAF_OFFSET. Currently, this is 32GB and in the extent view,
		a block offset of 32GB / sb_blocksize. On a 4KB block filesystem, this is 0x800000 (8388608 decimal).
	*/
	leaf := XFS_DIR2_LEAF_OFFSET / blockSize
	var table dataTable
	total := int64(0)
	for _, rec := range recs {
		p := rec.Unpack()
		if int64(p.StartOff) >= leaf || p.BlockCount == 0 {
			continue
		}
		table = append(table, dataRun{logical: int64(p.StartOff), count: int64(p.BlockCount), block: sb.BlockToPhysicalOffset(p.StartBlock)})
		if total += int64(p.BlockCount); total > maxDirBytes/blockSize {
			return xerrors.Errorf("directory too large: more than %d bytes", int64(maxDirBytes))
		}
	}
	// A real directory names each block once; a crafted one can name the same
	// blocks again and again.
	sort.Slice(table, func(i, j int) bool { return table[i].block < table[j].block })
	for i := 1; i < len(table); i++ {
		if table[i].block < table[i-1].block+table[i-1].count {
			return xerrors.Errorf("directory block %d is used twice", table[i].block)
		}
	}
	sort.Slice(table, func(i, j int) bool { return table[i].logical < table[j].logical })

	per := int64(1) << sb.Dirblklog
	buf := make([]byte, 0, per*blockSize)
	next := int64(0) // the logical block that continues buf
	for _, run := range table {
		if run.logical < next {
			return xerrors.Errorf("directory extents overlap at block %d", run.logical)
		}
		for i := int64(0); i < run.count; i++ {
			logical := run.logical + i
			if len(buf) > 0 && logical != next || len(buf) == 0 && logical%per != 0 {
				return xerrors.Errorf("incomplete directory block at %d", logical)
			}
			data, err := xfs.readBlockAt(run.block + i)
			if err != nil {
				return xerrors.Errorf("failed to read block: %w", err)
			}
			buf = append(buf, data...)
			if next = logical + 1; next%per == 0 {
				if err := fn(buf); err != nil {
					return xerrors.Errorf("failed to read directory block %d: %w", logical, err)
				}
				buf = buf[:0]
			}
		}
	}
	if len(buf) > 0 {
		return xerrors.Errorf("incomplete directory block at %d", next)
	}
	return nil
}

func parseEntry(r io.Reader, i8count bool, hasFtype bool) (*Dir2SfEntry, error) {
	var entry Dir2SfEntry
	if err := binary.Read(r, binary.BigEndian, &entry.Namelen); err != nil {
		return nil, err
	}

	if err := binary.Read(r, binary.BigEndian, &entry.Offset); err != nil {
		return nil, err
	}
	buf := make([]byte, entry.Namelen)
	i, err := r.Read(buf)
	if err != nil {
		return nil, err
	}
	if i != int(entry.Namelen) {
		return nil, xerrors.Errorf("read name error: %s", string(buf))
	}
	entry.EntryName = string(buf)
	if hasFtype {
		if err := binary.Read(r, binary.BigEndian, &entry.Filetype); err != nil {
			return nil, err
		}
	}

	if i8count {
		if err := binary.Read(r, binary.BigEndian, &entry.Inumber); err != nil {
			return nil, err
		}
	} else {
		if err := binary.Read(r, binary.BigEndian, &entry.Inumber32); err != nil {
			return nil, err
		}
		entry.Inumber = uint64(entry.Inumber32)
	}

	return &entry, nil
}

func (ic InodeCore) IsDir() bool {
	return ic.Mode&0xF000 == 0x4000
}

func (ic InodeCore) IsRegular() bool {
	return ic.Mode&0xF000 == 0x8000
}

func (ic InodeCore) IsSocket() bool {
	return ic.Mode&0xF000 == 0xC000
}

func (ic InodeCore) IsSymlink() bool {
	return ic.Mode&0xF000 == 0xA000
}

// isFree reports whether the inode is unallocated. XFS clears the whole mode
// when it frees an inode, as the kernel's xfs_ifree does.
func (ic InodeCore) isFree() bool {
	return ic.Mode == 0
}

func (ic InodeCore) isSupported() bool {
	return ic.Version >= 1 && ic.Version <= 3
}

// https://github.com/torvalds/linux/blob/d2b6f8a179194de0ffc4886ffc2c4358d86047b8/fs/xfs/libxfs/xfs_bmap_btree.c#L60
func (b BmbtRec) Unpack() BmbtIrec {
	return BmbtIrec{
		StartOff:   (b.L0 & Mask64Lo(64-BMBT_EXNTFLAG_BITLEN)) >> 9,
		StartBlock: ((b.L0 & Mask64Lo(9)) << 43) | (b.L1 >> 21),
		BlockCount: b.L1 & Mask64Lo(21),
		State:      uint8(b.L0 >> 63),
	}
}

func Mask64Lo(n int64) uint64 {
	return (1 << n) - 1
}
