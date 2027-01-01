// Package runinfo builds the kind specific details of a backup run from its
// snapshot. Agents report them when a backup finishes; the console builds
// the same for backups it finds on storage.
package runinfo

import (
	"encoding/json"
	"path"
	"strconv"

	"github.com/max-zit/backupzit/internal/repo"
)

// Image is the disk layout of an image backup: one disk as an object (as
// before several disks were possible), several as a list.
func Image(sn *repo.Snapshot) json.RawMessage {
	var b []byte
	if len(sn.Images) == 1 {
		b, _ = json.Marshal(sn.Images[0])
	} else {
		b, _ = json.Marshal(sn.Images)
	}
	return b
}

// GuestSummary describes a virtual machine or container in a VM backup.
type GuestSummary struct {
	VMID        int    `json:"vmid"`
	Type        string `json:"type"`
	Name        string `json:"name"`
	Consistency string `json:"consistency"`
	Platform    string `json:"platform,omitempty"`
	Disks       int    `json:"disks"`
	Size        uint64 `json:"size"`
	Stored      uint64 `json:"stored"` // bytes with data
	// New is what the backup added to the repository for the guest, as stored
	// (0.88; nil: not known).
	New *uint64 `json:"new,omitempty"`
	// Changed is the number of disks of which only the blocks changed
	// since the previous backup were read (changed block tracking).
	Changed int `json:"changed,omitempty"`
	// HotAdd is the number of disks read through hot-add (VMware).
	HotAdd int `json:"hot_add,omitempty"`
	// Excluded are the disk files the job left out of the backup.
	Excluded []string `json:"excluded,omitempty"`
	// Independent are the VMware disks in independent mode, which vSphere
	// does not snapshot and the backup leaves out (0.73).
	Independent []string `json:"independent,omitempty"`
	// Files is the number of volumes stored as files rather than as disk
	// images (Proxmox LXC containers on ZFS); they are browsed in the
	// snapshot's tree below Path.
	Files int    `json:"files,omitempty"`
	Path  string `json:"path,omitempty"`
}

// Guests lists the guests of a VM backup.
func Guests(sn *repo.Snapshot) json.RawMessage {
	var sum []GuestSummary
	for _, g := range sn.Guests {
		s := GuestSummary{VMID: g.VMID, Type: g.Type, Name: g.Name, Consistency: g.Consistency, Disks: len(g.Disks), Platform: g.Platform, New: g.New}
		for _, d := range g.ExcludedDisks {
			if d.Reason == "independent" {
				s.Independent = append(s.Independent, d.Path)
				continue
			}
			s.Excluded = append(s.Excluded, d.Path)
		}
		for _, d := range g.Disks {
			s.Size += d.Size
			if d.Files() {
				s.Stored += d.Bytes
				s.Files++
				s.Path = path.Dir(d.Path)
				continue
			}
			if d.Via == "hot-add" {
				s.HotAdd++
			}
			if d.Image >= 0 && d.Image < len(sn.Images) && len(sn.Images[d.Image].Partitions) == 1 {
				p := sn.Images[d.Image].Partitions[0]
				s.Stored += p.StoredBytes
				if p.Method == "changed-blocks" {
					s.Changed++
				}
			}
		}
		sum = append(sum, s)
	}
	b, _ := json.Marshal(map[string]any{"guests": sum})
	return b
}

// SystemSummary describes the machine of a Linux system backup.
type SystemSummary struct {
	OS          string          `json:"os"`
	UEFI        bool            `json:"uefi"`
	Disks       []SystemDisk    `json:"disks"`
	FileSystems []repo.SystemFS `json:"file_systems"`
	VGs         []string        `json:"vgs,omitempty"`
}

// SystemDisk is a disk of a Linux system backup.
type SystemDisk struct {
	Name  string `json:"name"`
	Size  uint64 `json:"size"`
	Table string `json:"table"`
	Parts int    `json:"partitions"`
}

// System summarizes the disk layout of a Linux system backup.
func System(sn *repo.Snapshot) json.RawMessage {
	lay := sn.System
	if lay == nil {
		return nil
	}
	sum := SystemSummary{OS: lay.OS, UEFI: lay.UEFI, FileSystems: lay.FileSystems}
	for _, d := range lay.Disks {
		sum.Disks = append(sum.Disks, SystemDisk{Name: d.Name, Size: d.Size, Table: d.Table, Parts: len(d.Partitions)})
	}
	for _, v := range lay.VGs {
		sum.VGs = append(sum.VGs, v.Name)
	}
	b, _ := json.Marshal(map[string]any{"system": sum})
	return b
}

// SQL lists the databases of a database backup.
func SQL(sn *repo.Snapshot) json.RawMessage {
	b, _ := json.Marshal(map[string]any{"sql": sn.SQL})
	return b
}

// GuestKeys names the guests in the details of a VM backup run: the VM ID
// where the platform has one, otherwise the name. Nil for other runs.
func GuestKeys(details []byte) []string {
	var d struct {
		Guests []GuestSummary `json:"guests"`
	}
	if len(details) == 0 || json.Unmarshal(details, &d) != nil {
		return nil
	}
	var keys []string
	for _, g := range d.Guests {
		if g.VMID != 0 {
			keys = append(keys, strconv.Itoa(g.VMID))
		} else {
			keys = append(keys, g.Name)
		}
	}
	return keys
}
