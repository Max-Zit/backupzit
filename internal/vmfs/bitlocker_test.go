package vmfs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/max-zit/backupzit/internal/imaging"
)

// bootSector crafts the first sector of a volume: OEM ID, a FAT32 BPB
// signature (as BitLocker and FAT32 have) and the 55AA end mark.
func bootSector(oem string, guidAt424 bool) []byte {
	b := make([]byte, 8192)
	copy(b[0:3], []byte{0xeb, 0x58, 0x90})
	copy(b[3:11], oem)
	binary.LittleEndian.PutUint16(b[11:], 512)
	copy(b[82:90], "FAT32   ")
	if guidAt424 {
		copy(b[424:], bdeGUID)
	}
	b[510], b[511] = 0x55, 0xaa
	return b
}

// #181: a BitLocker volume (Windows 11 device encryption, BitLocker To
// Go on a FAT drive) has a FAT32-looking boot sector and was shown as vfat.
func TestDetectBitLocker(t *testing.T) {
	tests := []struct {
		name string
		b    []byte
		fs   string
	}{
		{"BitLocker (Vista and newer)", bootSector("-FVE-FS-", false), "bitlocker"},
		{"BitLocker with identifier", bootSector("-FVE-FS-", true), "bitlocker"},
		{"BitLocker To Go on FAT", bootSector("MSWIN4.1", true), "bitlocker"},
		{"plain FAT32", bootSector("MSWIN4.1", false), "vfat"},
		{"FAT32 of mkfs", bootSector("mkfs.fat", false), "vfat"},
		{"NTFS", bootSector("NTFS    ", false), "ntfs"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := Volume{Size: int64(len(tt.b)), r: bytes.NewReader(tt.b)}
			detect(&v)
			if v.FS != tt.fs {
				t.Fatalf("detected %q, want %q", v.FS, tt.fs)
			}
			if v.FS == "bitlocker" {
				if v.Browsable() {
					t.Error("a BitLocker volume is browsable")
				}
				if _, err := Open(v); !errors.Is(err, imaging.ErrBitLockerBrowse) {
					t.Errorf("Open: %v, want the BitLocker message", err)
				}
			}
		})
	}
}

// A disk whose only file system is BitLocker says why nothing can be
// browsed; with another browsable volume, that one is opened.
func TestFindVolumeBitLocker(t *testing.T) {
	vols := []Volume{{ID: "p1", FS: "vfat"}, {ID: "p2", FS: "bitlocker"}}
	if _, err := FindVolume(vols, ""); !errors.Is(err, imaging.ErrBitLockerBrowse) {
		t.Errorf("FindVolume: %v, want the BitLocker message", err)
	}
	if _, err := FindVolume(vols[:1], ""); !errors.Is(err, ErrNotBrowsable) {
		t.Errorf("FindVolume without BitLocker: %v", err)
	}
	vols = append(vols, Volume{ID: "p3", FS: "ntfs"})
	if v, err := FindVolume(vols, ""); err != nil || v.ID != "p3" {
		t.Errorf("FindVolume = %s, %v, want p3", v.ID, err)
	}
}

// A partitionless BitLocker disk is one volume, not an MBR.
func TestBitLockerWholeDisk(t *testing.T) {
	b := bootSector("-FVE-FS-", false)
	disk := make([]byte, 128<<10)
	copy(disk, b)
	vols, err := Volumes(bytes.NewReader(disk), int64(len(disk)))
	if err != nil || len(vols) != 1 || vols[0].ID != "disk" || vols[0].FS != "bitlocker" {
		t.Fatalf("volumes %+v, %v", vols, err)
	}
}
