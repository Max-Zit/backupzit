package imaging

import (
	"slices"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
)

// #113: an image job names its disk by serial number or partition table ID
// and never falls back to the disk that has its number now.
func TestJobDiskResolve(t *testing.T) {
	sys := Disk{Number: 0, Model: "Virtual Disk ", Serial: "SYS-1", Size: 128 << 30, Style: StyleGPT, GPTDiskID: "aaaa", System: true, Partitions: []Partition{
		{Number: 1, Offset: 1 << 20, GPTID: "{11111111-1111-1111-1111-111111111111}"},
		{Number: 3, Offset: 200 << 20, GPTID: "33333333-3333-3333-3333-333333333333"},
	}}
	csv := Disk{Number: 38, Model: "MSFT Virtual HD", Serial: "CSV-6T", Size: 6 << 40, Style: StyleGPT, GPTDiskID: "BBBB", Partitions: []Partition{{Number: 2, Offset: 1 << 20, GPTID: "22222222-2222-2222-2222-222222222222"}}}
	k, err := JobDiskOf(sys, []int{3})
	if err != nil {
		t.Fatal(err)
	}
	if k.Model != "Virtual Disk" || k.GPTDiskID != "AAAA" || len(k.Partitions) != 1 || k.Partitions[0].GPTID != "33333333-3333-3333-3333-333333333333" {
		t.Fatalf("key: %+v", k)
	}
	// After a reboot the system disk is disk 5 and the CSV has number 0.
	moved := sys
	moved.Number = 5
	csv0 := csv
	csv0.Number = 0
	d, parts, err := k.Resolve([]Disk{csv0, moved})
	if err != nil || d.Number != 5 || !slices.Equal(parts, []int{3}) {
		t.Fatalf("renumbered: %v %v %v", d, parts, err)
	}
	// The disk is gone: no other disk instead.
	if _, _, err := k.Resolve([]Disk{csv0}); err == nil || !strings.Contains(err.Error(), "is not connected now") || !strings.Contains(err.Error(), "serial SYS-1") {
		t.Fatalf("missing: %v", err)
	}
	// A partition removed since.
	cut := moved
	cut.Partitions = cut.Partitions[:1]
	if _, _, err := k.Resolve([]Disk{cut}); err == nil || !strings.Contains(err.Error(), "choose its partitions again") {
		t.Fatalf("partition gone: %v", err)
	}
	// Two disks with one serial number: the GPT disk ID tells them apart;
	// with that equal too, nothing is backed up.
	twin := moved
	twin.Number, twin.GPTDiskID = 6, "CCCC"
	if d, _, err := k.Resolve([]Disk{twin, moved}); err != nil || d.Number != 5 {
		t.Fatalf("twin with another disk ID: %v %v", d, err)
	}
	twin.GPTDiskID = "aaaa"
	if _, _, err := k.Resolve([]Disk{twin, moved}); err == nil || !strings.Contains(err.Error(), "disks 6, 5 all fit") {
		t.Fatalf("identical twins: %v", err)
	}
	// Without a serial number: by GPT disk ID only (a VM disk of the same
	// size and model with another ID is another disk).
	noSerial := Disk{Number: 1, Model: "Virtual Disk", Size: 60 << 30, Style: StyleGPT, GPTDiskID: "dddd", Partitions: []Partition{{Number: 2, Offset: 1 << 20, GPTID: "44444444-4444-4444-4444-444444444444"}}}
	kn, err := JobDiskOf(noSerial, nil)
	if err != nil {
		t.Fatal(err)
	}
	other := noSerial
	other.GPTDiskID = "EEEE"
	if _, _, err := kn.Resolve([]Disk{other}); err == nil {
		t.Fatal("a disk with another GPT disk ID was taken")
	}
	// MBR partitions by offset.
	mbr := Disk{Number: 2, Model: "Old HDD", Size: 500 << 30, Style: StyleMBR, MBRSignature: 0x1234ABCD, Partitions: []Partition{{Number: 1, Offset: 1 << 20}, {Number: 2, Offset: 101 << 20}}}
	km, err := JobDiskOf(mbr, []int{2})
	if err != nil || km.Partitions[0].Offset != 101<<20 {
		t.Fatalf("mbr key: %+v %v", km, err)
	}
	mbr.Number = 7
	if d, parts, err := km.Resolve([]Disk{mbr}); err != nil || d.Number != 7 || !slices.Equal(parts, []int{2}) {
		t.Fatalf("mbr: %v %v %v", d, parts, err)
	}
	// A disk without serial number and partition table ID cannot be named.
	if _, err := JobDiskOf(Disk{Number: 9, Model: "x", Size: 5, Style: StyleRaw}, nil); err == nil {
		t.Fatal("raw disk without serial number got a key")
	}
	// From the layout a backup recorded (agents before 0.66: no serial).
	img := repo.DiskImage{Number: 0, Model: "Virtual Disk ", Size: 128 << 30, Style: StyleGPT, GPTDiskID: "aaaa", Partitions: []repo.PartitionImage{{Number: 3, Offset: 200 << 20, GPTID: "33333333-3333-3333-3333-333333333333"}}}
	ki, err := JobDiskOfImage(img, []int{3})
	if err != nil || ki.Serial != "" || ki.GPTDiskID != "AAAA" {
		t.Fatalf("from image: %+v %v", ki, err)
	}
	if d, parts, err := ki.Resolve([]Disk{csv0, moved}); err != nil || d.Number != 5 || !slices.Equal(parts, []int{3}) {
		t.Fatalf("from image, renumbered: %v %v %v", d, parts, err)
	}
}
