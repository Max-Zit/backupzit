package imaging

import (
	"io"
	"strings"
)

const mbrTypeNTFS = 0x07

// dataPartition tells whether p holds files Windows normally shows as a
// volume.
func dataPartition(p Partition) bool {
	switch strings.ToUpper(p.GPTType) {
	case GPTTypeBasicData, gptTypeLDMData:
		return true
	case "":
		return p.MBRType == mbrTypeNTFS || p.MBRType == mbrTypeLDM
	}
	return false
}

// hasLDM tells whether d is a dynamic disk.
func hasLDM(d *Disk) bool {
	for _, p := range d.Partitions {
		if ldmType(p.GPTType, p.MBRType) {
			return true
		}
	}
	return false
}

// withLDMTail adds the end of an MBR disk to its head when it is a dynamic disk.
func withLDMTail(f io.ReaderAt, d *Disk, head []byte) ([]byte, uint32, error) {
	if d.Style != StyleMBR || !hasLDM(d) || d.Size < 2*ldmTailSize {
		return head, 0, nil
	}
	tail := make([]byte, ldmTailSize)
	if _, err := f.ReadAt(tail, int64(d.Size-ldmTailSize)); err != nil { // #nosec G115 -- the size of a disk
		return head, 0, err
	}
	return append(head, tail...), ldmTailSize, nil
}
