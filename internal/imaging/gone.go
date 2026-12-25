package imaging

import (
	"slices"
	"strings"
	"time"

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
	if l := jobImages(sns, tags, nil); len(l) > 0 {
		return l[0]
	}
	return nil
}

// jobImages are the image backups among sns of the job in tags, newest
// first, without those of another console (foreign, may be nil).
func jobImages(sns []*repo.Snapshot, tags []string, foreign func(*repo.Snapshot) bool) []*repo.Snapshot {
	i := slices.IndexFunc(tags, func(t string) bool { return strings.HasPrefix(t, "job:") })
	if i < 0 {
		return nil
	}
	var out []*repo.Snapshot
	for _, sn := range sns {
		if len(sn.Images) > 0 && slices.Contains(sn.Tags, tags[i]) && (foreign == nil || !foreign(sn)) {
			out = append(out, sn)
		}
	}
	slices.SortStableFunc(out, func(a, b *repo.Snapshot) int { return b.Time.Compare(a.Time) })
	return out
}

// goneHold is how long the last backup of a disk that is gone is kept
// besides the retention, counted from that backup.
const goneHold = 90 * 24 * time.Hour

// goneKeys are the disks in earlier backups of the job (newest first) that
// an All disks job neither images now nor leaves out, by the name retention
// knows them (repo.MissingDisk). Every backup records them, not only the
// first one without the disk: that one goes with the retention too, and the
// last backup of the disk would go right after it. After goneHold the disk
// counts as taken out on purpose.
func goneKeys(images []*repo.Snapshot, now AllDisksChoice, exclude []DiskKey, at time.Time) []string {
	var out []string
	seen := map[string]bool{}
	for _, sn := range images {
		if at.Sub(sn.Time) > goneHold {
			break
		}
		for _, img := range GoneDisks(sn, now, exclude) {
			if k := repo.MissingDisk(img); !seen[k] {
				seen[k] = true
				out = append(out, k)
			}
		}
	}
	return out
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
