package imaging

import (
	"slices"
	"strings"

	"github.com/max-zit/backupzit/internal/repo"
)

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

// previousImage is the newest image backup among sns of the job in tags
// ("job:N"); nil without one, or for a backup made outside a job.
func previousImage(sns []*repo.Snapshot, tags []string) *repo.Snapshot {
	i := slices.IndexFunc(tags, func(t string) bool { return strings.HasPrefix(t, "job:") })
	if i < 0 {
		return nil
	}
	var newest *repo.Snapshot
	for _, sn := range sns {
		if len(sn.Images) > 0 && slices.Contains(sn.Tags, tags[i]) && (newest == nil || sn.Time.After(newest.Time)) {
			newest = sn
		}
	}
	return newest
}

// GoneDisks are the disks in the job's previous backup prev that an All
// disks job neither images now nor leaves out.
func GoneDisks(prev *repo.Snapshot, now AllDisksChoice, exclude []DiskKey) []repo.DiskImage {
	if prev == nil {
		return nil
	}
	have := map[string]bool{}
	for _, d := range slices.Concat(now.Disks, now.Left) {
		have[repo.MissingDisk(repo.DiskImage{Serial: d.Serial, GPTDiskID: d.GPTDiskID, MBRSignature: d.MBRSignature})] = true
		// Backups of agents before 0.66 have no serial number.
		have[repo.MissingDisk(repo.DiskImage{GPTDiskID: d.GPTDiskID, MBRSignature: d.MBRSignature})] = true
	}
	for _, k := range exclude {
		have[repo.MissingDisk(repo.DiskImage{Serial: k.Serial, GPTDiskID: k.GPTDiskID, MBRSignature: k.MBRSignature})] = true
	}
	var out []repo.DiskImage
	for _, img := range prev.Images {
		k := repo.MissingDisk(img)
		if k == "" || have[k] || have[repo.MissingDisk(repo.DiskImage{GPTDiskID: img.GPTDiskID, MBRSignature: img.MBRSignature})] && (img.GPTDiskID != "" || img.MBRSignature != 0) {
			continue
		}
		out = append(out, img)
	}
	return out
}
