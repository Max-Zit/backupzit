// Package imaging backs up and restores whole disks and partitions.
package imaging

import (
	"fmt"
	"strings"
)

// Partition table styles.
const (
	StyleMBR = "mbr"
	StyleGPT = "gpt"
	StyleRaw = "raw"
)

// Well-known GPT partition types.
const (
	GPTTypeEFI       = "C12A7328-F81F-11D2-BA4B-00A0C93EC93B"
	GPTTypeMSR       = "E3C9E316-0B5C-4DB8-817D-F92DF00215AE"
	GPTTypeBasicData = "EBD0A0A2-B9E5-4433-87C0-68B6B72699C7"
	GPTTypeRecovery  = "DE94BBA4-06D1-4D40-A16A-BFD50179D6AC"
)

// Disk describes a physical disk and its partitions.
type Disk struct {
	Number       int    `json:"number"`
	Model        string `json:"model,omitempty"`
	Serial       string `json:"serial,omitempty"`
	Size         uint64 `json:"size"`
	SectorSize   uint32 `json:"sector_size"`
	Style        string `json:"style"`
	GPTDiskID    string `json:"gpt_disk_id,omitempty"`
	MBRSignature uint32 `json:"mbr_signature,omitempty"`
	System       bool   `json:"system,omitempty"` // holds the running Windows
	// Bus is "usb", "sd", "virtual-file" (a mounted VHD/ISO), "removable"
	// or "" for internal disks.
	Bus        string      `json:"bus,omitempty"`
	Partitions []Partition `json:"partitions"`
}

// Partition describes one partition and the volume on it, if any.
type Partition struct {
	Number        int    `json:"number"`
	Offset        uint64 `json:"offset"`
	Length        uint64 `json:"length"`
	GPTType       string `json:"gpt_type,omitempty"`
	GPTID         string `json:"gpt_id,omitempty"`
	GPTAttributes uint64 `json:"gpt_attributes,omitempty"`
	Name          string `json:"name,omitempty"`
	MBRType       uint8  `json:"mbr_type,omitempty"`
	Bootable      bool   `json:"bootable,omitempty"`

	VolumeGUIDPath string   `json:"-"`
	MountPoints    []string `json:"mount_points,omitempty"`
	FileSystem     string   `json:"file_system,omitempty"`
	Label          string   `json:"label,omitempty"`

	// behind names the other volumes in this partition, of a dynamic disk.
	//lint:ignore U1000 set and read on Windows only
	behind []string
}

// Kind returns a short human description of the partition's role.
func (p Partition) Kind() string {
	switch strings.ToUpper(p.GPTType) {
	case GPTTypeEFI:
		return "EFI System"
	case GPTTypeMSR:
		return "Microsoft Reserved"
	case GPTTypeRecovery:
		return "Recovery"
	case GPTTypeBasicData:
		return "Basic data"
	}
	switch p.MBRType {
	case 0x07:
		return "NTFS/exFAT"
	case 0x0B, 0x0C:
		return "FAT32"
	case 0x27:
		return "Recovery"
	case 0x83:
		return "Linux"
	case 0xEE:
		return "GPT protective"
	}
	if p.GPTType != "" {
		return "GPT " + p.GPTType
	}
	return fmt.Sprintf("type 0x%02x", p.MBRType)
}

// Describe returns e.g. `C: "Windows" NTFS`.
func (p Partition) Describe() string {
	var parts []string
	for _, m := range p.MountPoints {
		parts = append(parts, strings.TrimRight(m, `\`))
	}
	if p.Label != "" {
		parts = append(parts, fmt.Sprintf("%q", p.Label))
	}
	if p.FileSystem != "" {
		parts = append(parts, p.FileSystem)
	}
	parts = append(parts, "("+p.Kind()+")")
	return strings.Join(parts, " ")
}

// End is the first byte after the partition.
func (p Partition) End() uint64 { return p.Offset + p.Length }

// noPartitionTable tells whether the first sector of a disk holds no
// partition table: it lacks the boot signature 55 AA that every MBR, and
// the protective MBR of a GPT disk, ends with. Windows reports such a disk
// (never initialized, "Not Initialized" in Disk Management) as MBR without
// partitions; it is listed as StyleRaw instead (#61). A sector too short
// to tell counts as a table.
func noPartitionTable(sector0 []byte) bool {
	return len(sector0) >= 512 && (sector0[510] != 0x55 || sector0[511] != 0xAA)
}

// AllDisks selects every internal disk in an image job ("all disks").
const AllDisks = -1

// InAllDisks tells whether "all disks" includes d: internal disks with a
// partition table. USB and SD disks, mounted VHD files and removable
// media are left out (an external backup disk must not image itself);
// they can still be chosen on their own.
func InAllDisks(d Disk) bool {
	return d.Style != StyleRaw && len(d.Partitions) > 0 && d.Bus == ""
}

// AllDisksChoice is what an All disks job images.
type AllDisksChoice struct {
	Disks []*Disk // the internal disks to image (InAllDisks), in the order listed
	Left  []*Disk // internal disks the job leaves out
	// Missing are the left-out disks not connected now (or changed: another
	// size, a new serial number): nothing to leave out, not an error.
	Missing []DiskKey
}

// ChooseAllDisks picks the disks of an All disks job from the disks listed
// now: every internal disk except those exclude names (#83). Disks are
// told apart by their DiskKey, never by their number.
func ChooseAllDisks(all []Disk, exclude []DiskKey) AllDisksChoice {
	var c AllDisksChoice
	found := make([]bool, len(exclude))
	for i := range all {
		d := &all[i]
		left := false
		for j, k := range exclude {
			if k.Matches(*d) {
				found[j], left = true, true
			}
		}
		switch {
		case !InAllDisks(*d):
		case left:
			c.Left = append(c.Left, d)
		default:
			c.Disks = append(c.Disks, d)
		}
	}
	for j, k := range exclude {
		if !found[j] {
			c.Missing = append(c.Missing, k)
		}
	}
	return c
}

// Notes describes the choice for the run's message: the disks left out and
// those not connected now.
func (c AllDisksChoice) Notes() []string {
	var out []string
	if len(c.Left) > 0 {
		var s []string
		for _, d := range c.Left {
			s = append(s, fmt.Sprintf("disk %d (%s)", d.Number, d.Key()))
		}
		out = append(out, "Left out: "+strings.Join(s, "; "))
	}
	if len(c.Missing) > 0 {
		var s []string
		for _, k := range c.Missing {
			s = append(s, k.String())
		}
		out = append(out, "Not connected, nothing to leave out: "+strings.Join(s, "; "))
	}
	return out
}

// PartRef addresses partition num of disk image img of a snapshot in one
// number (img*1000 + num); for the first image it is the partition
// number itself, as before snapshots could hold several disks.
func PartRef(img, num int) int { return img*1000 + num }

// SplitPartRef is the reverse of PartRef.
func SplitPartRef(ref int) (img, num int) { return ref / 1000, ref % 1000 }
