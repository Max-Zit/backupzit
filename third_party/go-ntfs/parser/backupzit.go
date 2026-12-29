package parser

// This file is not part of go-ntfs: it holds what BackupZit added so that a
// crafted volume, such as the disk of a VM, cannot use up the memory or a CPU
// core (see NOTICE.BackupZit).

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
)

// work limits what one call of the user of the library makes it do. Many of
// its functions return no error; the first one is kept here.
type work struct {
	ctx     context.Context
	limited bool
	left    int64
	calls   int
	err     error
}

var errTooMuchWork = errors.New("damaged NTFS file system: too many attributes and index entries")

// StartWork begins an operation that may look at limit attributes and index
// entries and ends with ctx. EndWork returns the first error since then: what
// the functions called in between returned is not complete if there is one.
// Only one goroutine may use the context until EndWork.
func (self *NTFSContext) StartWork(ctx context.Context, limit int64) {
	self.work = work{ctx: ctx, limited: true, left: limit}
}

// EndWork ends the operation begun by StartWork.
func (self *NTFSContext) EndWork() error {
	err := self.work.err
	self.work = work{}
	return err
}

// fail keeps the first error of an operation.
func (self *NTFSContext) fail(err error) {
	if self.work.err == nil {
		self.work.err = err
	}
}

// spend takes n attributes or entries from the limit of the operation.
func (self *NTFSContext) spend(n int64) error {
	w := &self.work
	if w.err != nil || !w.limited {
		return w.err
	}
	if w.left -= n; w.left < 0 {
		w.err = errTooMuchWork
	} else if w.calls++; w.calls%1024 == 0 {
		w.err = w.ctx.Err()
	}
	return w.err
}

// readFull reads until buf is full or the data ends: a RangeReader may return
// less than there is.
func readFull(r io.ReaderAt, buf []byte, offset int64) (int, error) {
	n := 0
	for n < len(buf) {
		k, err := r.ReadAt(buf[n:], offset+int64(n))
		n += k
		if err != nil && err != io.EOF {
			return n, err
		}
		if k == 0 {
			break
		}
	}
	return n, nil
}

// readAttributeList returns the contents of an $ATTRIBUTE_LIST.
func readAttributeList(ntfs *NTFSContext, attr *NTFS_ATTRIBUTE) ([]byte, error) {
	size := attr.DataSize()
	if size < 0 || size > MAX_ATTRIBUTE_LIST_SIZE {
		return nil, fmt.Errorf("damaged NTFS file system: an attribute list of %d bytes", size)
	}
	buf := make([]byte, size)
	n, err := readFull(attr.Data(ntfs), buf, 0)
	if err != nil {
		return nil, fmt.Errorf("read an attribute list: %w", err)
	}
	return buf[:n], nil
}

// errStopWalk ends WalkDir without an error of its own.
var errStopWalk = errors.New("stop")

// Dir returns the entries of a directory, none when its index is damaged.
func (self *MFT_ENTRY) Dir(ntfs *NTFSContext) []*INDEX_RECORD_ENTRY {
	result := []*INDEX_RECORD_ENTRY{}
	if err := self.WalkDir(ntfs, func(record *INDEX_RECORD_ENTRY) error {
		result = append(result, record)
		return nil
	}); err != nil {
		return nil
	}
	return result
}

const indexBlockSize = 0x1000

// WalkDir calls fn for the entries of a directory index and returns the first
// error, of fn or of the index: it never ends early without one. Index blocks
// no longer in use may hold entries of deleted files.
func (self *MFT_ENTRY) WalkDir(ntfs *NTFSContext, fn func(*INDEX_RECORD_ENTRY) error) error {
	walk := func(node *INDEX_NODE_HEADER) error {
		records, err := node.GetRecords(ntfs)
		if err != nil {
			return err
		}
		for _, record := range records {
			if err := fn(record); err != nil {
				return err
			}
		}
		return nil
	}

	// The index of a directory with many fragments has several
	// $INDEX_ALLOCATION attributes, each with a part of the clusters.
	var parts []*NTFS_ATTRIBUTE
	attributes := self.EnumerateAttributes(ntfs)
	if ntfs.work.err != nil {
		return ntfs.work.err
	}
	for _, attr := range attributes {
		attr_type := attr.Type().Value
		if attr_type != ATTR_TYPE_INDEX_ROOT && attr_type != ATTR_TYPE_INDEX_ALLOCATION {
			continue
		}
		// Files of $Extend have indexes of other things than names.
		if name := attr.Name(); name != "" && name != "$I30" {
			continue
		}
		if attr_type == ATTR_TYPE_INDEX_ALLOCATION {
			if attr.IsResident() {
				return errors.New("damaged NTFS folder: a resident $INDEX_ALLOCATION")
			}
			parts = append(parts, attr)
			continue
		}
		if !attr.IsResident() {
			return errors.New("damaged NTFS folder: a non-resident $INDEX_ROOT")
		}
		if err := walk(self.Profile.INDEX_ROOT(attr.Data(ntfs), 0).Node()); err != nil {
			return err
		}
	}
	if len(parts) == 0 {
		return nil
	}

	sort.Slice(parts, func(i, j int) bool {
		return parts[i].Runlist_vcn_start() < parts[j].Runlist_vcn_start()
	})
	next := uint64(0)
	for _, part := range parts {
		if part.Runlist_vcn_start() != next {
			return fmt.Errorf("damaged NTFS folder: the index has no clusters from %d on", next)
		}
		next = part.Runlist_vcn_end() + 1
	}
	size := parts[0].DataSize() // only the first part has it
	if size < 0 || size > MAX_INDEX_SIZE {
		return fmt.Errorf("damaged NTFS folder: an index of %d bytes", size)
	}
	reader := &RangeReader{runs: joinAllVCNs(ntfs, parts)}
	bitmap := indexBitmap(ntfs, attributes)
	// Damage counts in a block that is in use only. The entries of the others are
	// taken all the same: what was not written back yet when the disk was copied
	// may be there.
	inUse := func(block int64) bool {
		return block/8 < int64(len(bitmap)) && bitmap[block/8]&(1<<(block%8)) != 0
	}
	buf := make([]byte, CapInt64(size, 1<<20))
	for offset := int64(0); offset < size; offset += int64(len(buf)) {
		if err := ntfs.spend(1); err != nil {
			return err
		}
		if ctx := ntfs.work.ctx; ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		buf = buf[:CapInt64(size-offset, int64(len(buf)))]
		n, err := readFull(reader, buf, offset)
		if err != nil {
			return fmt.Errorf("read the index of the folder: %w", err)
		}
		if n < len(buf) {
			return fmt.Errorf("damaged NTFS folder: the index ends after %d of %d bytes", offset+int64(n), size)
		}
		blocks := bytes.NewReader(buf)
		for i := 0; i < len(buf); i += indexBlockSize {
			// A block that was never used holds anything.
			used := inUse((offset + int64(i)) / indexBlockSize)
			if !bytes.HasPrefix(buf[i:], []byte("INDX")) {
				if used {
					return errors.New("damaged NTFS folder: an index block in use is not one")
				}
				continue
			}
			index, err := DecodeSTANDARD_INDEX_HEADER(ntfs, blocks, int64(i), indexBlockSize)
			if err != nil {
				if used {
					return fmt.Errorf("damaged NTFS folder: %w", err)
				}
				continue
			}
			records, err := index.Node().GetRecords(ntfs)
			if err != nil {
				if used || bitmap == nil || ntfs.work.err != nil {
					return err
				}
				continue
			}
			for _, record := range records {
				if err := fn(record); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// joinMFTParts joins the parts of $MFT that are known, up to the first gap: a
// part behind one would be read at the wrong place.
func joinMFTParts(ntfs *NTFSContext, parts []*NTFS_ATTRIBUTE) []*MappedReader {
	sort.SliceStable(parts, func(i, j int) bool {
		return parts[i].Runlist_vcn_start() < parts[j].Runlist_vcn_start()
	})
	next := uint64(0)
	var joined []*NTFS_ATTRIBUTE
	for _, p := range parts {
		if p.IsResident() || p.Runlist_vcn_start() != next {
			break
		}
		joined = append(joined, p)
		next = p.Runlist_vcn_end() + 1
	}
	if len(joined) == 0 {
		return nil
	}
	return joinAllVCNs(ntfs, joined)
}

// indexBitmap returns the $BITMAP of a folder's index, which says what index
// blocks are in use (nil: not known).
func indexBitmap(ntfs *NTFSContext, attributes []*NTFS_ATTRIBUTE) []byte {
	for _, attr := range attributes {
		if attr.Type().Value != attrTypeBitmap || attr.Name() != "$I30" || !attr.IsResident() && attr.Runlist_vcn_start() != 0 {
			continue
		}
		size := attr.DataSize()
		if size < 0 || size > MAX_INDEX_SIZE/indexBlockSize/8+8 {
			return nil
		}
		buf := make([]byte, size)
		if n, err := readFull(attr.Data(ntfs), buf, 0); err != nil || int64(n) < size {
			return nil
		}
		return buf
	}
	return nil
}

const attrTypeBitmap = 0xB0
