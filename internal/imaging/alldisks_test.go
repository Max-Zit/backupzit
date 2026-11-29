package imaging

import (
	"strings"
	"testing"
)

func TestInAllDisks(t *testing.T) {
	part := []Partition{{Number: 1}}
	for _, c := range []struct {
		d    Disk
		want bool
	}{
		{Disk{Style: "gpt", Partitions: part}, true},
		{Disk{Style: "mbr", Partitions: part, System: true}, true},
		{Disk{Style: "gpt", Partitions: part, Bus: "usb"}, false},
		{Disk{Style: "gpt", Partitions: part, Bus: "virtual-file"}, false},
		{Disk{Style: "mbr", Partitions: part, Bus: "sd"}, false},
		{Disk{Style: StyleRaw}, false},
		{Disk{Style: "gpt"}, false},
	} {
		if got := InAllDisks(c.d); got != c.want {
			t.Errorf("%+v: %v", c.d, got)
		}
	}
	for _, c := range [][2]int{{0, 3}, {1, 2}, {4, 128}} {
		if img, num := SplitPartRef(PartRef(c[0], c[1])); img != c[0] || num != c[1] {
			t.Errorf("PartRef(%d, %d) round trip: %d %d", c[0], c[1], img, num)
		}
	}
	if PartRef(0, 3) != 3 {
		t.Error("the first disk must keep plain partition numbers")
	}
}

// #61: a disk that was never initialized (Windows reports it as an empty
// MBR) has no boot signature in its first sector; an MBR, a protective MBR
// and a 4 KiB sector with the signature at 510 have one.
func TestNoPartitionTable(t *testing.T) {
	signed := func(n int) []byte {
		b := make([]byte, n)
		b[510], b[511] = 0x55, 0xAA
		return b
	}
	for what, c := range map[string]struct {
		sec  []byte
		want bool
	}{
		"all zeros (new disk)":   {make([]byte, 512), true},
		"leftover data, no 55AA": {append(make([]byte, 510), 0xAA, 0x55), true},
		"MBR":                    {signed(512), false},
		"4 KiB sector with MBR":  {signed(4096), false},
		"4 KiB sector, zeros":    {make([]byte, 4096), true},
		"too short to tell":      {make([]byte, 100), false},
		"nothing read":           {nil, false},
	} {
		if got := noPartitionTable(c.sec); got != c.want {
			t.Errorf("%s: %v, want %v", what, got, c.want)
		}
	}
}

// #83: All disks leaves out the disks named by serial number, model and
// size (by the GPT disk ID or MBR signature when a disk has no serial
// number), whatever their number; USB disks stay out as before, and an
// excluded disk that is not connected is reported, not an error.
func TestChooseAllDisks(t *testing.T) {
	part := []Partition{{Number: 1}}
	list := func(first int) []Disk {
		n := func(i int) int { return first + i }
		return []Disk{
			{Number: n(0), Model: "System SSD", Serial: "SYS-1", Size: 500 << 30, Style: StyleGPT, GPTDiskID: "AAAA", System: true, Partitions: part},
			{Number: n(1), Model: "Games NVMe ", Serial: " GAME-7", Size: 2 << 40, Style: StyleGPT, GPTDiskID: "BBBB", Partitions: part},
			{Number: n(2), Model: "Virtual Disk", Size: 100 << 30, Style: StyleGPT, GPTDiskID: "3f2504e0-4f89-11d3-9a0c-0305e82c3301", Partitions: part},
			{Number: n(3), Model: "Old HDD", Size: 80 << 30, Style: StyleMBR, MBRSignature: 0x1234ABCD, Partitions: part},
			{Number: n(4), Model: "USB Backup", Serial: "USB-9", Size: 4 << 40, Style: StyleGPT, Bus: "usb", Partitions: part},
			{Number: n(5), Model: "Blank", Serial: "NEW-1", Size: 1 << 40, Style: StyleRaw},
		}
	}
	disks := list(0)
	exclude := []DiskKey{
		{Model: "Games NVMe", Serial: "GAME-7", Size: 2 << 40},
		{Model: "Virtual Disk", Size: 100 << 30, GPTDiskID: "3F2504E0-4F89-11D3-9A0C-0305E82C3301"},
		{Model: "Gone", Serial: "OLD-3", Size: 1 << 40}, // not connected
		disks[4].Key(), // USB: left out anyway, so neither left out nor missing
	}
	for _, first := range []int{0, 3} { // the numbers change, the choice does not
		c := ChooseAllDisks(list(first), exclude)
		var got, left []string
		for _, d := range c.Disks {
			got = append(got, d.Model)
		}
		for _, d := range c.Left {
			left = append(left, d.Model)
		}
		if strings.Join(got, ",") != "System SSD,Old HDD" || strings.Join(left, ",") != "Games NVMe ,Virtual Disk" {
			t.Errorf("first disk %d: imaged %q, left out %q", first, got, left)
		}
		if len(c.Missing) != 1 || c.Missing[0].Serial != "OLD-3" {
			t.Errorf("first disk %d: missing %+v", first, c.Missing)
		}
	}
	notes := ChooseAllDisks(disks, exclude).Notes()
	if len(notes) != 2 || notes[0] != "Left out: disk 1 (Games NVMe, 2.0 TiB, serial GAME-7); disk 2 (Virtual Disk, 100.0 GiB, GPT disk ID 3F2504E0-4F89-11D3-9A0C-0305E82C3301)" ||
		notes[1] != "Not connected, nothing to leave out: Gone, 1.0 TiB, serial OLD-3" {
		t.Errorf("notes %q", notes)
	}
	// Without exclusions: every internal disk, as before.
	if c := ChooseAllDisks(disks, nil); len(c.Disks) != 4 || len(c.Left) != 0 || len(c.Missing) != 0 || c.Notes() != nil {
		t.Errorf("no exclusions: %+v", c)
	}
	// The MBR signature names a disk without a serial number; another size
	// or signature is another disk.
	mbr := DiskKey{Model: "Old HDD", Size: 80 << 30, MBRSignature: 0x1234ABCD}
	if !mbr.Matches(disks[3]) || (DiskKey{Model: "Old HDD", Size: 81 << 30, MBRSignature: 0x1234ABCD}).Matches(disks[3]) ||
		(DiskKey{Model: "Old HDD", Size: 80 << 30, MBRSignature: 1}).Matches(disks[3]) {
		t.Error("MBR signature match")
	}
}

func TestDiskKey(t *testing.T) {
	// A serial number makes the partition table ID irrelevant: the disk
	// stays left out when it is partitioned anew.
	d := Disk{Model: " Samsung SSD ", Serial: " S6P1 ", Size: 1 << 40, Style: StyleGPT, GPTDiskID: "abcd"}
	if k := d.Key(); k != (DiskKey{Model: "Samsung SSD", Serial: "S6P1", Size: 1 << 40}) {
		t.Errorf("key %+v", k)
	}
	d.GPTDiskID = "ffff"
	if !(DiskKey{Model: "Samsung SSD", Serial: "S6P1", Size: 1 << 40, GPTDiskID: "abcd"}).Matches(d) {
		t.Error("a new partition table changed a disk with a serial number")
	}
	for _, k := range []DiskKey{
		{Model: "Disk", Size: 1 << 30},              // neither serial number nor ID
		{Model: "Disk", Serial: "X"},                // no size
		{Model: "Disk", Size: 1 << 30, Serial: " "}, // blank serial number
	} {
		if k.Usable() {
			t.Errorf("%+v is usable", k)
		}
		if k.Matches(Disk{Model: "Disk", Size: 1 << 30, Style: StyleMBR}) {
			t.Errorf("%+v matches a disk", k)
		}
	}
	if s := (DiskKey{Size: 1 << 30, MBRSignature: 0xAB}).String(); s != "disk, 1.0 GiB, disk signature 000000AB" {
		t.Errorf("String %q", s)
	}
}
