package ext4

import (
	"bytes"
	"encoding/binary"
	"io"
	"io/fs"
	"path"
	"strings"
	"sync/atomic"

	"golang.org/x/xerrors"
)

var (
	_ fs.FS        = &FileSystem{}
	_ fs.ReadDirFS = &FileSystem{}
	_ fs.StatFS    = &FileSystem{}
)

// FileSystem is implemented io/fs interface
type FileSystem struct {
	r *io.SectionReader

	sb Superblock
	// lastGroup is the group descriptor read last (see groupDescriptor).
	lastGroup atomic.Value

	cache Cache[string, any]
}

func readPadding(r io.Reader) error {
	_, err := readBlock(r, GroupZeroPadding)
	if err != nil {
		return err
	}
	return nil
}

func parseSuperBlock(r io.Reader) (Superblock, error) {
	err := readPadding(r)
	if err != nil {
		return Superblock{}, xerrors.Errorf("failed to seek padding: %w", err)
	}
	b, err := readBlock(r, 1024)
	if err != nil {
		return Superblock{}, xerrors.Errorf("failed to read super block: %w", err)
	}
	var sb Superblock
	if err := binary.Read(b, binary.LittleEndian, &sb); err != nil {
		return Superblock{}, xerrors.Errorf("failed to binary read super block: %w", err)
	}
	if sb.Magic != 0xEF53 {
		return Superblock{}, xerrors.New("unsupported block")
	}
	if sb.BlockPerGroup == 0 || sb.InodePerGroup == 0 {
		return Superblock{}, xerrors.Errorf("invalid super block: blocks per group %d, inodes per group %d",
			sb.BlockPerGroup, sb.InodePerGroup)
	}
	return sb, nil
}

// minBlocksPerGroup is the smallest value mke2fs accepts (-g), for every
// block size from 1 to 64 KiB.
const minBlocksPerGroup = 256

// NewFS is created io/fs.FS for ext4 filesystem
func NewFS(r io.SectionReader, cache Cache[string, any]) (*FileSystem, error) {
	sb, err := parseSuperBlock(&r)
	if err != nil {
		return nil, xerrors.Errorf("failed to parse super block: %w", err)
	}
	// A crafted superblock must not make the reader divide by zero or
	// allocate gigabytes (block size, group counts): BackupZit opens guest
	// file systems in its console.
	if sb.LogBlockSize > 6 || sb.BlockPerGroup == 0 || sb.InodePerGroup == 0 || sb.InodeSize < 128 || int64(sb.InodeSize) > sb.GetBlockSize() {
		return nil, xerrors.New("implausible ext4 superblock")
	}
	// Only a file system of one group (a small image not made by mke2fs) may
	// have fewer blocks in a group.
	if sb.BlockPerGroup < minBlocksPerGroup && sb.GetGroupDescriptorTableCount() > 1 {
		return nil, xerrors.Errorf("implausible ext4 superblock: %d blocks per group", sb.BlockPerGroup)
	}
	if maxGroups := r.Size()/(sb.GetBlockSize()*int64(sb.BlockPerGroup)) + 1; int64(sb.GetGroupDescriptorTableCount()) > maxGroups {
		return nil, xerrors.Errorf("ext4 superblock names %d block groups, the volume holds at most %d", sb.GetGroupDescriptorTableCount(), maxGroups)
	}

	numBlockGroups := int64(sb.GetGroupDescriptorTableCount())
	numBlockGroups2 := uint32((uint64(sb.InodeCount) + uint64(sb.InodePerGroup) - 1) / uint64(sb.InodePerGroup))
	if numBlockGroups != int64(numBlockGroups2) {
		return nil, xerrors.Errorf("Block/inode mismatch: %d %d %d", sb.GetBlockCount(), numBlockGroups, numBlockGroups2)
	}

	// The descriptors are read when they are needed (groupDescriptor); the
	// table has to lie in the volume.
	if end := sb.groupDescriptorOffset(numBlockGroups); !sb.FeatureIncompatMetaBg() && end > r.Size() {
		return nil, xerrors.Errorf("the group descriptors end at %d, the volume at %d", end, r.Size())
	}

	if cache == nil {
		cache = &mockCache[string, any]{}
	}
	fs := &FileSystem{
		r:     &r,
		sb:    sb,
		cache: cache,
	}
	return fs, nil
}

func (ext4 *FileSystem) ReadDir(path string) ([]fs.DirEntry, error) {
	const op = "read directory"

	dirEntries, err := ext4.readDirEntry(path)
	if err != nil {
		return nil, ext4.wrapError(op, path, err)
	}
	return dirEntries, nil
}

func (ext4 *FileSystem) readDirEntry(name string) ([]fs.DirEntry, error) {
	fileInfos, err := ext4.listFileInfo(rootInodeNumber)
	if err != nil {
		return nil, xerrors.Errorf("failed to list file infos: %w", err)
	}

	var currentIno int64
	cleanedPath := path.Clean(name)
	dirs := strings.Split(strings.Trim(cleanedPath, "/"), "/")
	if len(dirs) == 1 && (dirs[0] == "." || dirs[0] == "") {
		dirEntries := make([]fs.DirEntry, 0, len(fileInfos))
		for _, fileInfo := range fileInfos {
			if fileInfo.Name() == "." || fileInfo.Name() == ".." {
				continue
			}
			dirEntries = append(dirEntries, dirEntry{fileInfo})
		}
		return dirEntries, nil
	}

	for i, dir := range dirs {
		found := false
		for _, fileInfo := range fileInfos {
			if fileInfo.Name() != dir {
				continue
			}
			if !fileInfo.IsDir() {
				return nil, xerrors.Errorf("%s is file, directory: %w", fileInfo.Name(), fs.ErrNotExist)
			}
			found = true
			currentIno = fileInfo.ino
		}

		if !found {
			return nil, fs.ErrNotExist
		}

		fileInfos, err = ext4.listFileInfo(currentIno)
		if err != nil {
			return nil, xerrors.Errorf("failed to list directory entries inode(%d): %w", currentIno, err)
		}
		if i != len(dirs)-1 {
			continue
		}

		dirEntries := make([]fs.DirEntry, 0, len(fileInfos))
		for _, fileInfo := range fileInfos {
			// Skip current directory and parent directory
			// infinit loop in walkDir
			if fileInfo.Name() == "." || fileInfo.Name() == ".." {
				continue
			}

			dirEntries = append(dirEntries, dirEntry{fileInfo})
		}
		return dirEntries, nil
	}
	return nil, fs.ErrNotExist
}

// MaxDirEntries bounds the names of one folder: a crafted one can hold
// hundreds of millions in blocks that take no space in the image.
var MaxDirEntries = 4 << 20 // a variable for tests

// dirListing collects the names of one folder.
type dirListing struct {
	ext4  *FileSystem
	infos []FileInfo
	// inodes are those read so far: the names of one inode (hard links)
	// share it.
	inodes map[uint32]*listedInode
}

func (l *dirListing) add(name string, ino uint32) error {
	if len(l.infos) >= MaxDirEntries {
		return xerrors.Errorf("directory too large: more than %d entries", MaxDirEntries)
	}
	inode := l.inodes[ino]
	if inode == nil {
		full, err := l.ext4.getInode(int64(ino))
		if err != nil {
			return xerrors.Errorf("failed to get inode(%d): %w", ino, err)
		}
		inode = newListedInode(full)
		l.inodes[ino] = inode
	}
	l.infos = append(l.infos, FileInfo{name: name, ino: int64(ino), inode: inode})
	return nil
}

func (ext4 *FileSystem) listFileInfo(ino int64) ([]FileInfo, error) {
	l := dirListing{ext4: ext4, inodes: map[uint32]*listedInode{}}
	if err := ext4.eachEntry(ino, l.add); err != nil {
		return nil, xerrors.Errorf("failed to get directory entries: %w", err)
	}
	return l.infos, nil
}

// eachBlockEntry calls add for the names in one directory block, without
// "." and "..".
func eachBlockEntry(block []byte, add func(name string, ino uint32) error) error {
	const header = 8 // inode, length of the entry, length of the name, type
	blockSize := len(block)
	for len(block) >= header {
		ino := binary.LittleEndian.Uint32(block)
		size := int(binary.LittleEndian.Uint16(block[4:]))
		if blockSize == 1<<16 && (size == 0 || size == 1<<16-1) {
			size = blockSize // which 16 bits do not hold
		}
		end := header + int(block[6])
		if end > len(block) {
			return xerrors.Errorf("directory entry name of %d bytes in the last %d of the block", block[6], len(block)-header)
		}
		if size < end || size > len(block) {
			break
		}
		// Inode 0 marks an unused entry (deleted, or the checksum at the end).
		if ino != 0 {
			if name := string(block[header:end]); name != "." && name != ".." {
				if err := add(name, ino); err != nil {
					return err
				}
			}
		}
		block = block[size:]
	}
	return nil
}

// directoryRuns returns the block map of a directory.
func (ext4 *FileSystem) directoryRuns(inode *Inode) (blockRuns, error) {
	if inode.Flags&INLINE_DATA_FL != 0 {
		return nil, readable(inode.Flags)
	}
	if !inode.UsesExtents() {
		runs, err := inode.indirectRuns(ext4)
		if err != nil {
			return nil, xerrors.Errorf("failed to get block addresses: %w", err)
		}
		return runs, nil
	}
	extents, err := ext4.Extents(inode)
	if err != nil {
		return nil, xerrors.Errorf("failed to get extents: %w", err)
	}
	var runs blockRuns
	for _, e := range extents {
		if e.IsUninitialized() {
			return nil, xerrors.Errorf("uninitialized extent at logical block %d of a directory", e.Block)
		}
		runs = append(runs, blockRun{logical: int64(e.Block), count: int64(e.GetLen()), phys: e.offset() * ext4.sb.GetBlockSize()})
	}
	return runs, nil
}

// dirReader reads the blocks of one directory, each block of the disk once:
// a crafted directory can name the same block again and again, and its
// entries would fill the memory.
type dirReader struct {
	ext4 *FileSystem
	runs blockRuns
	seen map[int64]bool
}

// maxDirBlocks and maxDirBytes bound the blocks of one directory (4 GiB with
// blocks of 4 KiB and more).
const (
	maxDirBlocks = 1 << 20
	maxDirBytes  = 4 << 30
)

// block reads the block at a byte offset of the disk.
func (d *dirReader) block(offset int64) ([]byte, error) {
	if d.seen[offset] {
		return nil, xerrors.Errorf("directory block at offset %#x is used twice", offset)
	}
	if d.seen == nil {
		d.seen = map[int64]bool{}
	}
	if n := int64(len(d.seen)); n >= maxDirBlocks || n >= maxDirBytes/d.ext4.sb.GetBlockSize() {
		return nil, xerrors.New("directory too large")
	}
	d.seen[offset] = true
	buf := make([]byte, d.ext4.sb.GetBlockSize())
	if _, err := d.ext4.r.ReadAt(buf, offset); err != nil {
		return nil, xerrors.Errorf("failed to read block at offset %#x: %w", offset, err)
	}
	return buf, nil
}

// logical reads a logical block of the directory.
func (d *dirReader) logical(n uint32) ([]byte, error) {
	offset, ok := d.runs.find(int64(n), d.ext4.sb.GetBlockSize())
	if !ok {
		return nil, xerrors.Errorf("logical block %d not found in block map", n)
	}
	return d.block(offset)
}

// parseDxBlockNumbers extracts logical block numbers from dx_entry data.
// data starts right after the DxCountLimit (at the block field of the header entry).
func parseDxBlockNumbers(data []byte, count uint16) []uint32 {
	blocks := make([]uint32, 0, count)

	if count == 0 {
		return blocks
	}

	// Header entry: only the block field (4 bytes, no hash)
	if len(data) < 4 {
		return blocks
	}
	blocks = append(blocks, binary.LittleEndian.Uint32(data[:4]))

	// Remaining entries: each 8 bytes (hash:4 + block:4)
	for i := uint16(1); i < count; i++ {
		off := int(4 + (i-1)*8)
		if off+8 > len(data) {
			break
		}
		blocks = append(blocks, binary.LittleEndian.Uint32(data[off+4:off+8]))
	}

	return blocks
}

// collectLeafBlocks recursively traverses HTree internal nodes to collect
// all leaf block numbers.
func (ext4 *FileSystem) collectLeafBlocks(dir *dirReader, nodeBlocks []uint32, remainingDepth uint8) ([]uint32, error) {
	if remainingDepth == 0 {
		return nodeBlocks, nil
	}

	var leafBlocks []uint32
	for _, nodeBlock := range nodeBlocks {
		data, err := dir.logical(nodeBlock)
		if err != nil {
			return nil, xerrors.Errorf("failed to read internal node block %d: %w", nodeBlock, err)
		}

		// Internal node layout:
		// 0x00-0x07: fake dirent (8 bytes)
		// 0x08-0x0B: DxCountLimit (4 bytes)
		// 0x0C+: dx_entry data (block0 + remaining entries)
		if len(data) < 0x0C {
			return nil, xerrors.New("htree internal node block too small")
		}

		var cl DxCountLimit
		if err := binary.Read(bytes.NewReader(data[0x08:0x0C]), binary.LittleEndian, &cl); err != nil {
			return nil, xerrors.Errorf("failed to parse dx_countlimit in internal node: %w", err)
		}
		if cl.Count > cl.Limit {
			return nil, xerrors.Errorf("htree internal node: count (%d) exceeds limit (%d)", cl.Count, cl.Limit)
		}

		childBlocks := parseDxBlockNumbers(data[0x0C:], cl.Count)

		leaves, err := ext4.collectLeafBlocks(dir, childBlocks, remainingDepth-1)
		if err != nil {
			return nil, err
		}
		if len(leafBlocks)+len(leaves) > maxDirBlocks {
			return nil, xerrors.New("directory too large")
		}
		leafBlocks = append(leafBlocks, leaves...)
	}

	return leafBlocks, nil
}

// eachEntryHTree calls add for all directory entries of an HTree-indexed directory
// by traversing the hash tree structure and reading only leaf blocks.
func (ext4 *FileSystem) eachEntryHTree(inode *Inode, add func(name string, ino uint32) error) error {
	runs, err := ext4.directoryRuns(inode)
	if err != nil {
		return xerrors.Errorf("failed to build block map: %w", err)
	}
	dir := &dirReader{ext4: ext4, runs: runs}

	// Read root block (logical block 0)
	rootData, err := dir.logical(0)
	if err != nil {
		return xerrors.Errorf("failed to read htree root block: %w", err)
	}

	// Root block layout:
	// 0x00-0x0B: dot entry (12 bytes)
	// 0x0C-0x17: dotdot entry (12 bytes)
	// 0x18-0x1F: DxRootInfo (8 bytes)
	// 0x20-0x23: DxCountLimit (4 bytes)
	// 0x24+: dx_entry data (block0 + remaining entries)
	if len(rootData) < 0x24 {
		return xerrors.New("htree root block too small")
	}

	var rootInfo DxRootInfo
	if err := binary.Read(bytes.NewReader(rootData[0x18:0x20]), binary.LittleEndian, &rootInfo); err != nil {
		return xerrors.Errorf("failed to parse dx_root_info: %w", err)
	}
	maxLevels := uint8(2)
	if ext4.sb.FeatureIncompatLargedir() {
		maxLevels = 3
	}
	if rootInfo.IndirectLevels > maxLevels {
		return xerrors.Errorf("htree indirect_levels (%d) exceeds maximum (%d)", rootInfo.IndirectLevels, maxLevels)
	}

	var cl DxCountLimit
	if err := binary.Read(bytes.NewReader(rootData[0x20:0x24]), binary.LittleEndian, &cl); err != nil {
		return xerrors.Errorf("failed to parse dx_countlimit: %w", err)
	}
	if cl.Count > cl.Limit {
		return xerrors.Errorf("htree root: count (%d) exceeds limit (%d)", cl.Count, cl.Limit)
	}

	// Collect block numbers from root dx_entries
	rootBlocks := parseDxBlockNumbers(rootData[0x24:], cl.Count)

	// Traverse tree to collect all leaf block numbers
	leafBlocks, err := ext4.collectLeafBlocks(dir, rootBlocks, rootInfo.IndirectLevels)
	if err != nil {
		return xerrors.Errorf("failed to collect htree leaf blocks: %w", err)
	}

	// Read directory entries from each leaf block
	for _, logBlock := range leafBlocks {
		data, err := dir.logical(logBlock)
		if err != nil {
			return xerrors.Errorf("failed to read leaf block %d: %w", logBlock, err)
		}
		if err := eachBlockEntry(data, add); err != nil {
			return xerrors.Errorf("failed to read the entries of leaf block %d: %w", logBlock, err)
		}
	}
	return nil
}

// eachEntry calls add for the entries of a directory.
func (ext4 *FileSystem) eachEntry(ino int64, add func(name string, ino uint32) error) error {
	inode, err := ext4.getInode(ino)
	if err != nil {
		return xerrors.Errorf("failed to get inode(%d): %w", ino, err)
	}

	if inode.UsesDirectoryHashTree() {
		return ext4.eachEntryHTree(inode, add)
	}

	runs, err := ext4.directoryRuns(inode)
	if err != nil {
		return xerrors.Errorf("failed to build block map: %w", err)
	}
	dir := &dirReader{ext4: ext4}
	blockSize := ext4.sb.GetBlockSize()
	for _, run := range runs {
		for i := int64(0); i < run.count; i++ {
			data, err := dir.block(run.phys + i*blockSize)
			if err != nil {
				return xerrors.Errorf("failed to read directory: %w", err)
			}
			if err := eachBlockEntry(data, add); err != nil {
				return xerrors.Errorf("failed to read directory entries: %w", err)
			}
		}
	}
	return nil
}

func (ext4 *FileSystem) Stat(name string) (fs.FileInfo, error) {
	const op = "stat"

	f, err := ext4.Open(name)
	if err != nil {
		info, err := ext4.ReadDirInfo(name)
		if err != nil {
			return nil, ext4.wrapError(op, name, xerrors.Errorf("failed to read dir info: %w", err))
		}
		return info, nil
	}
	info, err := f.Stat()
	if err != nil {
		return nil, xerrors.Errorf("failed to stat file: %w", err)
	}
	return info, nil
}

func (ext4 *FileSystem) ReadDirInfo(name string) (fs.FileInfo, error) {
	if name == "/" {
		inode, err := ext4.getInode(rootInodeNumber)
		if err != nil {
			return nil, xerrors.Errorf("failed to parse root inode: %w", err)
		}
		return FileInfo{
			name:  "/",
			inode: newListedInode(inode),
		}, nil
	}
	name = strings.TrimRight(name, "/")
	dirs, dir := path.Split(name)
	dirEntries, err := ext4.readDirEntry(dirs)
	if err != nil {
		return nil, xerrors.Errorf("failed to read dir entry: %w", err)
	}
	for _, entry := range dirEntries {
		if entry.Name() == strings.Trim(dir, "/") {
			return entry.Info()
		}
	}
	return nil, fs.ErrNotExist
}

// maxSymlinkDepth is the maximum number of symlink resolutions allowed
// before returning an error, to prevent infinite loops.
// This matches the Linux kernel's MAXSYMLINKS.
const maxSymlinkDepth = 40

func (ext4 *FileSystem) Open(name string) (fs.File, error) {
	return ext4.openWithDepth(name, 0)
}

func (ext4 *FileSystem) openWithDepth(name string, symlinkDepth int) (fs.File, error) {
	const op = "open"

	name = strings.TrimPrefix(name, "/")
	if !fs.ValidPath(name) {
		return nil, ext4.wrapError(op, name, fs.ErrInvalid)
	}

	dirName, fileName := path.Split(name)
	entries, err := ext4.ReadDir(dirName)
	if err != nil {
		return nil, ext4.wrapError(op, name, xerrors.Errorf("failed to read directory: %w", err))
	}

	for _, entry := range entries {
		if entry.IsDir() || entry.Name() != fileName {
			continue
		}
		dir, ok := entry.(dirEntry)
		if !ok {
			return nil, xerrors.Errorf("unspecified error, entry is not dir entry %+v", entry)
		}

		fi := FileInfo{
			name:  fileName,
			ino:   dir.ino,
			inode: dir.inode,
		}

		// Resolve symlinks
		if dir.IsSymlink() {
			if symlinkDepth >= maxSymlinkDepth {
				return nil, ext4.wrapError(op, name, xerrors.New("too many levels of symbolic links"))
			}
			link, err := ext4.readLink(fi, name)
			if err != nil {
				return nil, ext4.wrapError(op, name, xerrors.Errorf("failed to read link: %w", err))
			}
			if !path.IsAbs(link) {
				link = path.Join(dirName, link)
			}
			return ext4.openWithDepth(link, symlinkDepth+1)
		}

		if err := readable(fi.inode.Flags); err != nil {
			return nil, ext4.wrapError(op, name, err)
		}
		var f *File
		if fi.inode.Flags&EXTENTS_FL != 0 {
			f, err = ext4.file(fi, name)
		} else {
			f, err = ext4.fileFromBlock(fi, name)
		}
		if err != nil {
			return nil, xerrors.Errorf("failed to get file(inode: %d): %w", dir.ino, err)
		}
		return f, nil
	}
	return nil, fs.ErrNotExist
}

// readable refuses files whose blocks do not hold their contents: read as block
// numbers or as they are, they gave wrong data without an error.
func readable(flags uint32) error {
	switch {
	case flags&INLINE_DATA_FL != 0:
		return xerrors.New("its data is kept inside the inode (inline_data), which is not supported")
	case flags&ENCRYPT_FL != 0:
		return xerrors.New("it is encrypted (fscrypt); its contents cannot be read here")
	}
	return nil
}

func (ext4 *FileSystem) ReadLink(name string) (string, error) {
	di, err := ext4.ReadDirInfo(name)
	if err != nil {
		return "", xerrors.Errorf("failed to read dir info: %w", err)
	}
	fi, ok := di.(FileInfo)
	if !ok {
		return "", xerrors.Errorf("unspecified error, entry is not file info %+v", fi)
	}
	if !fi.IsSymlink() {
		return "", xerrors.Errorf("file is not symlink: %w", fs.ErrInvalid)
	}
	return ext4.readLink(fi, name)
}

func (ext4 *FileSystem) readLink(fi FileInfo, name string) (string, error) {
	inode, err := ext4.getInode(fi.ino)
	if err != nil {
		return "", xerrors.Errorf("failed to get inode(%d): %w", fi.ino, err)
	}

	if err := readable(inode.Flags); err != nil {
		return "", err
	}
	// Depending on the target size, it is stored either in the inode block or the extents
	targetSize := inode.GetSize()
	if targetSize < 0 || targetSize > ext4.sb.GetBlockSize() {
		// A target is at most one block; a crafted size would be read as
		// zeros without end.
		return "", xerrors.Errorf("symbolic link target of %d bytes", targetSize)
	}
	if !inode.UsesExtents() && targetSize <= int64(len(inode.BlockOrExtents)) {
		target := string(inode.BlockOrExtents[:targetSize])
		return path.Clean(target), nil
	}

	// For symlinks stored in blocks, read the target using the File abstraction
	open := ext4.file
	if !inode.UsesExtents() {
		open = ext4.fileFromBlock
	}
	f, err := open(fi, name)
	if err != nil {
		return "", xerrors.Errorf("failed to create file reader: %w", err)
	}
	defer f.Close()

	target, err := io.ReadAll(f)
	if err != nil {
		return "", xerrors.Errorf("failed to read symlink target: %w", err)
	}

	return path.Clean(string(target)), nil
}

func (ext4 *FileSystem) Lstat(name string) (fs.FileInfo, error) {
	const op = "lstat"

	info, err := ext4.ReadDirInfo(name)
	if err != nil {
		return nil, ext4.wrapError(op, name, err)
	}
	return info, nil
}

func (ext4 *FileSystem) fileFromBlock(fi FileInfo, filePath string) (*File, error) {
	inode, err := ext4.getInode(fi.ino)
	if err != nil {
		return nil, xerrors.Errorf("failed to get inode(%d): %w", fi.ino, err)
	}
	dt, err := inode.indirectRuns(ext4)
	if err != nil {
		return nil, xerrors.Errorf("failed to get block addresses: %w", err)
	}

	return &File{
		fs:           ext4,
		FileInfo:     fi,
		currentBlock: -1,
		buffer:       bytes.NewBuffer(nil),
		filePath:     filePath,
		blockSize:    ext4.sb.GetBlockSize(),
		table:        dt,
		size:         fi.Size(),
	}, nil
}

func (ext4 *FileSystem) file(fi FileInfo, filePath string) (*File, error) {
	inode, err := ext4.getInode(fi.ino)
	if err != nil {
		return nil, xerrors.Errorf("failed to get inode(%d): %w", fi.ino, err)
	}
	extents, err := ext4.Extents(inode)
	if err != nil {
		return nil, err
	}

	var dt blockRuns
	for _, e := range extents {
		// Uninitialized (unwritten) extents should read as zeros;
		// omitting them from the table delegates to the sparse path in Read().
		if e.IsUninitialized() {
			continue
		}
		dt = append(dt, blockRun{logical: int64(e.Block), count: int64(e.GetLen()), phys: e.offset() * ext4.sb.GetBlockSize()})
	}

	return &File{
		fs:           ext4,
		FileInfo:     fi,
		currentBlock: -1,
		buffer:       bytes.NewBuffer(nil),
		filePath:     filePath,
		blockSize:    ext4.sb.GetBlockSize(),
		table:        dt,
		size:         fi.Size(),
	}, nil
}

func (ext4 *FileSystem) wrapError(op, path string, err error) error {
	return &fs.PathError{
		Op:   op,
		Path: path,
		Err:  err,
	}
}

func (ext4 *FileSystem) GetSuperBlock() Superblock {
	return ext4.sb
}
