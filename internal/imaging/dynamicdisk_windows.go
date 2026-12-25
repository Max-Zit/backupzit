package imaging

import "strings"

// gptTypeLDMData is a data partition of a dynamic disk, mbrTypeLDM the same
// on an MBR disk: Windows lists no volume at its place on the disk.
const (
	gptTypeLDMData = "AF9B60A0-1431-4F62-BC68-3311714A69AD"
	mbrTypeLDM     = 0x42
	mbrTypeNTFS    = 0x07
)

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
