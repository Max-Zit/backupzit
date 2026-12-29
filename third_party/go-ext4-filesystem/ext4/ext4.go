package ext4

import (
	"bytes"
	"encoding/binary"
	"io"
	"sort"

	"golang.org/x/xerrors"

	"github.com/masahiro331/go-ext4-filesystem/log"
)

/*
Ext4 Block Layout
+-----------------+------------------+-------------------+---------------------+-------------------+--------------+-------------+------------------+
| Group 0 Padding | ext4 Super Block | Group Descriptors | Reserved GDT Blocks | Data Block Bitmap | inode Bitmap | inode Table	| Data Blocks      |
+-----------------+------------------+-------------------+---------------------+-------------------+--------------+-------------+------------------+
| 1024 bytes      | 1 block	         | many blocks       | many blocks         | 1 block           | 1 block      | many blocks | many more blocks |
+-----------------+------------------+-------------------+---------------------+-------------------+--------------+-------------+------------------+
*/

const (
	// extentDepthRoot indicates no parent depth to validate against.
	extentDepthRoot = -1
)

var (
	ErrInodeNotFound = xerrors.New("inode not found")
)

func Check(r io.Reader) bool {
	_, err := parseSuperBlock(r)
	if err != nil {
		return false
	}
	return true
}

func (ext4 *FileSystem) Extents(inode *Inode) ([]Extent, error) {
	// A crafted tree can point many internal nodes at one block: at most as
	// many nodes and extents as the volume has blocks.
	budget := ext4.r.Size()/ext4.sb.GetBlockSize() + 16
	if budget > 1<<22 {
		budget = 1 << 22
	}
	extents, err := ext4.extents(inode.BlockOrExtents[:], nil, extentDepthRoot, &budget)
	if err != nil {
		return nil, xerrors.Errorf("failed to get extents: %w", err)
	}
	sort.Slice(extents, func(i, j int) bool {
		return extents[i].Block < extents[j].Block
	})
	return extents, nil
}

// groupDescriptorOffset returns where the descriptor of a block group is.
func (sb *Superblock) groupDescriptorOffset(group int64) int64 {
	size := int64(binary.Size(GroupDescriptor32{}))
	if sb.FeatureInCompat64bit() {
		size = int64(binary.Size(GroupDescriptor{}))
	}
	blockSize := sb.GetBlockSize()
	perBlock := blockSize / size
	if meta := group / perBlock; sb.FeatureIncompatMetaBg() && meta >= int64(sb.FirstMetaBg) {
		// Volumes with very many groups (small groups, or hundreds of
		// terabytes): each block of descriptors is in the first of the groups
		// it describes, behind the copy of the superblock if there is one.
		first := meta * perBlock
		block := int64(sb.FirstDataBlock) + first*int64(sb.BlockPerGroup)
		if sb.hasSuperblock(first) {
			block++
		}
		return block*blockSize + group%perBlock*size
	}
	return (int64(sb.FirstDataBlock)+1)*blockSize + group*size
}

// hasSuperblock tells whether a block group begins with a copy of the
// superblock.
func (sb *Superblock) hasSuperblock(group int64) bool {
	switch {
	case group == 0:
		return true
	case sb.FeatureCompatSparseSuper2():
		return group == int64(sb.BackupBgs[0]) || group == int64(sb.BackupBgs[1])
	case group == 1 || !sb.FeatureRoCompatSparseSuper():
		return true
	}
	for _, n := range []int64{3, 5, 7} {
		p := n
		for p < group {
			p *= n
		}
		if p == group {
			return true
		}
	}
	return false
}

type cachedGroup struct {
	group int64
	gd    GroupDescriptor
}

// groupDescriptor reads the descriptor of a block group. Only the last one is
// kept: a volume can have many millions of groups, a crafted one without
// taking any space in the image.
func (ext4 *FileSystem) groupDescriptor(group int64) (GroupDescriptor, error) {
	if c, ok := ext4.lastGroup.Load().(cachedGroup); ok && c.group == group {
		return c.gd, nil
	}
	c := cachedGroup{group: group}
	var part any = &c.gd.GroupDescriptor32
	if ext4.sb.FeatureInCompat64bit() {
		part = &c.gd
	}
	buf := make([]byte, binary.Size(part))
	if n, err := ext4.r.ReadAt(buf, ext4.sb.groupDescriptorOffset(group)); n < len(buf) {
		return GroupDescriptor{}, xerrors.Errorf("failed to read group descriptor %d: %w", group, err)
	}
	if err := binary.Read(bytes.NewReader(buf), binary.LittleEndian, part); err != nil {
		return GroupDescriptor{}, xerrors.Errorf("failed to parse group descriptor %d: %w", group, err)
	}
	ext4.lastGroup.Store(c)
	return c.gd, nil
}

func (ext4 *FileSystem) getInode(inodeAddress int64) (*Inode, error) {
	c, ok := ext4.cache.Get(inodeCacheKey(inodeAddress))
	if ok {
		i, ok := c.(Inode)
		if ok {
			return &i, nil
		}
	}

	bgdIndex := (inodeAddress - 1) / int64(ext4.sb.InodePerGroup)
	if groups := int64(ext4.sb.GetGroupDescriptorTableCount()); inodeAddress < 1 || bgdIndex >= groups {
		log.Logger.Debugf("inodeAddress: %d, InodePerGroup: %d, bgdIndex: %d", inodeAddress, ext4.sb.InodePerGroup, bgdIndex)
		return nil, xerrors.Errorf("failed to get inode: bgdIndex is out of range bgdIndex: %d groups: %d", bgdIndex, groups)
	}
	bgd, err := ext4.groupDescriptor(bgdIndex)
	if err != nil {
		return nil, err
	}
	index := (inodeAddress - 1) % int64(ext4.sb.InodePerGroup)
	physicalOffset := bgd.GetInodeTableLoc(ext4.sb.FeatureInCompat64bit())*ext4.sb.GetBlockSize() + index*int64(ext4.sb.InodeSize)

	inodeStructSize := int64(binary.Size(Inode{}))
	buf := make([]byte, inodeStructSize)

	// Read only the on-disk inode size; for ext2/ext3 (InodeSize=128)
	// the remaining bytes stay zero, giving safe defaults for extended fields.
	readSize := inodeStructSize
	if int64(ext4.sb.InodeSize) < readSize {
		readSize = int64(ext4.sb.InodeSize)
	}
	_, err = ext4.r.ReadAt(buf[:readSize], physicalOffset)
	if err != nil {
		return nil, xerrors.Errorf("failed to read inode: %w", err)
	}

	inode := Inode{}
	if err := binary.Read(bytes.NewReader(buf), binary.LittleEndian, &inode); err != nil {
		return nil, xerrors.Errorf("failed to read binary: %w", err)
	}

	ext4.cache.Add(inodeCacheKey(inodeAddress), inode)
	return &inode, nil
}

func (ext4 *FileSystem) extents(b []byte, extents []Extent, expectedDepth int, budget *int64) ([]Extent, error) {
	if *budget--; *budget < 0 {
		return nil, xerrors.New("extent tree larger than the volume")
	}
	extentReader := bytes.NewReader(b)
	extentHeader := &ExtentHeader{}
	err := binary.Read(extentReader, binary.LittleEndian, extentHeader)
	if err != nil {
		return nil, xerrors.Errorf("failed to parse extent header: %w", err)
	}

	if extentHeader.Magic != 0xF30A {
		return nil, xerrors.Errorf("invalid extent header magic: %#x", extentHeader.Magic)
	}

	if extentHeader.Depth > 5 {
		return nil, xerrors.Errorf("extent tree depth %d exceeds maximum of 5", extentHeader.Depth)
	}

	if expectedDepth >= 0 && int(extentHeader.Depth) != expectedDepth {
		return nil, xerrors.Errorf("extent tree depth %d does not match expected %d", extentHeader.Depth, expectedDepth)
	}

	if extentHeader.Entries > extentHeader.Max {
		return nil, xerrors.Errorf("extent header entries (%d) exceeds max (%d)", extentHeader.Entries, extentHeader.Max)
	}

	if extentHeader.Depth == 0 {
		for entry := uint16(0); entry < extentHeader.Entries; entry++ {
			var extent Extent
			err := binary.Read(extentReader, binary.LittleEndian, &extent)
			if err != nil {
				return nil, xerrors.Errorf("failed to read leaf node extent: %w", err)
			}
			extents = append(extents, extent)
			if *budget--; *budget < 0 {
				return nil, xerrors.New("extent tree larger than the volume")
			}
		}
	} else {
		for i := uint16(0); i < extentHeader.Entries; i++ {
			var extent ExtentInternal
			err := binary.Read(extentReader, binary.LittleEndian, &extent)
			if err != nil {
				return nil, xerrors.Errorf("failed to read internal extent: %w", err)
			}
			b := make([]byte, ext4.sb.GetBlockSize())
			physBlock := int64(extent.LeafHigh)<<32 | int64(extent.LeafLow)
			_, err = ext4.r.ReadAt(b, physBlock*ext4.sb.GetBlockSize())
			if err != nil {
				return nil, xerrors.Errorf("failed to read leaf node extent: %w", err)
			}

			extents, err = ext4.extents(b, extents, int(extentHeader.Depth)-1, budget)
			if err != nil {
				return nil, xerrors.Errorf("failed to get extents: %w", err)
			}
		}
	}
	return extents, nil
}

func (e *Extent) offset() int64 {
	return int64(e.StartHi)<<32 | int64(e.StartLo)
}

func readBlock(r io.Reader, size int64) (*bytes.Buffer, error) {
	buf := bytes.NewBuffer(nil)
	for i := int64(0); i < size/SectorSize; i++ {
		n, err := io.CopyN(buf, r, SectorSize)
		if err != nil {
			return nil, xerrors.Errorf("failed to read block: %w", err)
		}
		if n != SectorSize {
			return nil, xerrors.New("failed to read sector")
		}
	}
	return buf, nil
}
