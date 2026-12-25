package repo

import (
	"fmt"
	"strings"
)

// MissingGuest and MissingDisk are how SnapshotStats.Missing names a VM the
// job selects that was not on the host any more (moved to another one,
// deleted), and a disk of an "All disks" job that was in the job's previous
// backup and is gone, offline or without a partition table now. Retention
// keeps the newest backup that holds it while a newer backup misses it:
// without that, the backups made after it was gone pushed out the last ones
// that have it, while every run looked fine (0.82).
func MissingGuest(vmid int) string { return fmt.Sprintf("vm:%d", vmid) }

// MissingDisk names the disk of an image by what identifies it for good:
// its serial number or its partition table ("" when it has neither).
func MissingDisk(d DiskImage) string {
	switch {
	case strings.TrimSpace(d.Serial) != "":
		return "disk:" + strings.TrimSpace(d.Serial)
	case d.GPTDiskID != "":
		return "disk:" + strings.ToUpper(d.GPTDiskID)
	case d.MBRSignature != 0:
		return fmt.Sprintf("disk:%08X", d.MBRSignature)
	}
	return ""
}

// snapPart is something a newer backup may have failed on or missed: the
// names it is failed or missed by, and its name for people.
type snapPart struct {
	keys []string
	name string
}

func (sn *Snapshot) parts() []snapPart {
	var out []snapPart
	for _, g := range sn.Guests {
		p := snapPart{name: FailKey(g)}
		if p.name != "" {
			p.keys = append(p.keys, p.name)
		}
		if g.VMID != 0 {
			p.keys = append(p.keys, MissingGuest(g.VMID))
		}
		if len(p.keys) > 0 {
			out = append(out, p)
		}
	}
	for _, d := range sn.Images {
		if k := MissingDisk(d); k != "" {
			id := strings.TrimPrefix(k, "disk:")
			name := "disk " + id
			if m := strings.TrimSpace(d.Model); m != "" {
				name = "disk " + m + " (" + id + ")"
			}
			out = append(out, snapPart{keys: []string{k}, name: name})
		}
	}
	return out
}
