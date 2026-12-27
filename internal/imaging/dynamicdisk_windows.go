package imaging

import "strings"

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
