package imaging

import (
	"fmt"
	"strings"

	"github.com/max-zit/backupzit/internal/repo"
)

// JobDisk names the disk of an image job that backs up one disk, and the
// partitions it backs up (#113). Windows disk numbers are not stable: after
// a reboot, or when disks are added or removed (on a Hyper-V cluster node a
// cluster shared volume can take the number of the system disk), another
// disk has the job's number. So a job remembers its disk by model, size and
// serial number, or without a serial number by the ID of its partition
// table (GPT disk GUID or MBR disk signature), and its partitions by their
// GPT partition ID or, on MBR disks, by their offset. Before each backup the
// agent looks the disk up by these and refuses to back up when it is not
// connected or more than one disk fits, instead of backing up whatever disk
// has the number now.
type JobDisk struct {
	Model        string `json:"model,omitempty"`
	Serial       string `json:"serial,omitempty"`
	Size         uint64 `json:"size"`
	GPTDiskID    string `json:"gpt_disk_id,omitempty"`
	MBRSignature uint32 `json:"mbr_signature,omitempty"`
	// Partitions are the partitions the job backs up; none: the whole disk.
	Partitions []JobPartition `json:"partitions,omitempty"`
}

// JobPartition names a partition of a JobDisk: by its GPT partition ID, or
// on an MBR disk by its offset in bytes.
type JobPartition struct {
	GPTID  string `json:"gpt_id,omitempty"`
	Offset uint64 `json:"offset,omitempty"`
}

// JobDiskOf returns the JobDisk of d with the given partition numbers
// (nil: the whole disk).
func JobDiskOf(d Disk, parts []int) (JobDisk, error) {
	k := JobDisk{Model: strings.TrimSpace(d.Model), Serial: strings.TrimSpace(d.Serial), Size: d.Size}
	switch d.Style {
	case StyleGPT:
		k.GPTDiskID = strings.ToUpper(strings.TrimSpace(d.GPTDiskID))
	case StyleMBR:
		k.MBRSignature = d.MBRSignature
	}
	if !k.Usable() {
		return JobDisk{}, fmt.Errorf("disk %d has no serial number and no disk ID, so it cannot be told apart from other disks", d.Number)
	}
	for _, n := range parts {
		var p *Partition
		for i := range d.Partitions {
			if d.Partitions[i].Number == n {
				p = &d.Partitions[i]
			}
		}
		if p == nil {
			return JobDisk{}, fmt.Errorf("disk %d has no partition %d", d.Number, n)
		}
		jp, err := jobPartitionOf(d.Style, p.GPTID, p.Offset)
		if err != nil {
			return JobDisk{}, fmt.Errorf("partition %d of disk %d: %w", n, d.Number, err)
		}
		k.Partitions = append(k.Partitions, jp)
	}
	return k, nil
}

func jobPartitionOf(style, gptID string, offset uint64) (JobPartition, error) {
	if style == StyleGPT {
		id := strings.ToUpper(strings.Trim(strings.TrimSpace(gptID), "{}"))
		if id == "" {
			return JobPartition{}, fmt.Errorf("no GPT partition ID")
		}
		return JobPartition{GPTID: id}, nil
	}
	if offset == 0 {
		return JobPartition{}, fmt.Errorf("no offset")
	}
	return JobPartition{Offset: offset}, nil
}

// Usable reports whether k tells a disk apart: a size and a serial number
// or a partition table ID.
func (k JobDisk) Usable() bool {
	return k.Size > 0 && (k.Serial != "" || k.GPTDiskID != "" || k.MBRSignature != 0)
}

// SameDisk reports whether k and o name the same disk (partitions aside).
func (k JobDisk) SameDisk(o JobDisk) bool {
	return k.Model == o.Model && k.Serial == o.Serial && k.Size == o.Size && k.GPTDiskID == o.GPTDiskID && k.MBRSignature == o.MBRSignature
}

// tableMatches reports whether d has the partition table ID of k.
func (k JobDisk) tableMatches(d *Disk) bool {
	switch {
	case k.GPTDiskID != "":
		return d.Style == StyleGPT && strings.EqualFold(strings.TrimSpace(d.GPTDiskID), k.GPTDiskID)
	case k.MBRSignature != 0:
		return d.Style == StyleMBR && d.MBRSignature == k.MBRSignature
	}
	return false
}

// Resolve finds the disk k names among disks and the numbers of its
// partitions (nil: the whole disk). It never falls back to a disk number:
// when the disk is not there, or more than one disk fits, it returns an
// error that says so.
func (k JobDisk) Resolve(disks []Disk) (*Disk, []int, error) {
	if !k.Usable() {
		return nil, nil, fmt.Errorf("the job names its disk without a serial number or disk ID; open the job and choose its disk again")
	}
	var cand []*Disk
	for i := range disks {
		d := &disks[i]
		if d.Size != k.Size || strings.TrimSpace(d.Model) != k.Model {
			continue
		}
		if k.Serial != "" {
			if strings.TrimSpace(d.Serial) != k.Serial {
				continue
			}
		} else if !k.tableMatches(d) {
			continue
		}
		cand = append(cand, d)
	}
	if len(cand) > 1 && (k.GPTDiskID != "" || k.MBRSignature != 0) {
		var same []*Disk
		for _, d := range cand {
			if k.tableMatches(d) {
				same = append(same, d)
			}
		}
		cand = same
	}
	switch len(cand) {
	case 0:
		return nil, nil, fmt.Errorf("the disk of this job (%s) is not connected now, so nothing was backed up; no other disk is backed up in its place. If the disk was replaced, open the job and choose its disk again", k)
	case 1:
	default:
		var nums []string
		for _, d := range cand {
			nums = append(nums, fmt.Sprint(d.Number))
		}
		return nil, nil, fmt.Errorf("disks %s all fit the disk of this job (%s), so nothing was backed up; open the job and choose its disk again", strings.Join(nums, ", "), k)
	}
	d := cand[0]
	if len(k.Partitions) == 0 {
		return d, nil, nil
	}
	var parts []int
	for _, jp := range k.Partitions {
		n := -1
		for _, p := range d.Partitions {
			if (jp.GPTID != "" && strings.EqualFold(strings.Trim(p.GPTID, "{}"), jp.GPTID)) || (jp.GPTID == "" && jp.Offset != 0 && p.Offset == jp.Offset) {
				n = p.Number
				break
			}
		}
		if n < 0 {
			return nil, nil, fmt.Errorf("a partition this job backs up (%s) is no longer on disk %d (%s), so nothing was backed up; open the job and choose its partitions again", jp, d.Number, k)
		}
		parts = append(parts, n)
	}
	return d, parts, nil
}

// String describes the disk k names for messages, e.g.
// "Samsung SSD 870 EVO, 1.8 TiB, serial S6PXNX0R123456".
func (k JobDisk) String() string {
	parts := []string{k.Model, sizeText(k.Size)}
	if k.Model == "" {
		parts[0] = "disk"
	}
	switch {
	case k.Serial != "":
		parts = append(parts, "serial "+k.Serial)
	case k.GPTDiskID != "":
		parts = append(parts, "GPT disk ID "+k.GPTDiskID)
	case k.MBRSignature != 0:
		parts = append(parts, fmt.Sprintf("disk signature %08X", k.MBRSignature))
	}
	return strings.Join(parts, ", ")
}

// String describes p for messages.
func (p JobPartition) String() string {
	if p.GPTID != "" {
		return "partition ID " + p.GPTID
	}
	return fmt.Sprintf("partition at %s", sizeText(p.Offset))
}

// JobDiskOfImage returns the JobDisk of a disk as an image backup recorded
// it, with the given partition numbers of that backup (nil: the whole
// disk). Backups by agents older than 0.66 do not record serial numbers;
// their disk is named by its partition table ID.
func JobDiskOfImage(img repo.DiskImage, parts []int) (JobDisk, error) {
	d := Disk{Number: img.Number, Model: img.Model, Serial: img.Serial, Size: img.Size, Style: img.Style, GPTDiskID: img.GPTDiskID, MBRSignature: img.MBRSignature}
	for _, p := range img.Partitions {
		d.Partitions = append(d.Partitions, Partition{Number: p.Number, Offset: p.Offset, GPTID: p.GPTID})
	}
	return JobDiskOf(d, parts)
}
