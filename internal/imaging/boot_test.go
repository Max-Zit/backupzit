package imaging

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestBootFilesFor(t *testing.T) {
	cases := []struct {
		fw    Firmware
		style string
		files string
		warn  bool
	}{
		{Firmware{Type: FirmwareUEFI}, StyleGPT, "UEFI", false},
		{Firmware{Type: FirmwareBIOS}, StyleMBR, "BIOS", false},
		{Firmware{Type: FirmwareUEFI}, StyleMBR, "ALL", true},
		{Firmware{Type: FirmwareUEFI, SecureBoot: true}, StyleMBR, "ALL", true},
		{Firmware{Type: FirmwareBIOS}, StyleGPT, "UEFI", true},
		{Firmware{}, StyleMBR, "BIOS", false},
		{Firmware{}, StyleGPT, "UEFI", false},
	}
	for _, c := range cases {
		files, warn := BootFilesFor(c.fw, c.style)
		if files != c.files || (warn != "") != c.warn {
			t.Errorf("BootFilesFor(%+v, %s) = %q, %q", c.fw, c.style, files, warn)
		}
	}
}

func TestValidRecoveryKey(t *testing.T) {
	if !ValidRecoveryKey("123456-234567-345678-456789-567890-678901-789012-890123") {
		t.Error("valid key refused")
	}
	for _, k := range []string{"", "123456", "123456-234567-345678-456789-567890-678901-789012-89012x", "1234567-234567-345678-456789-567890-678901-789012-890123"} {
		if ValidRecoveryKey(k) {
			t.Errorf("%q accepted", k)
		}
	}
}

type badSectors struct{}

func (badSectors) ReadAt([]byte, int64) (int, error) { return 0, errors.New("CRC error") }

// Without a copy of the boot sector a repair that replaces it stops; one
// that leaves it alone, or that the user forces, says that there is none.
func TestBootSectorCopy(t *testing.T) {
	dir := t.TempDir()
	disk := bytes.NewReader(bytes.Repeat([]byte{7}, 64<<10))
	p := &Partition{Number: 2, Offset: 4096, Length: 32 << 10}
	if err := saveBootSector(disk, p, dir); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "partition2-boot-sector.bin")); err != nil || len(b) != 8192 || b[0] != 7 {
		t.Errorf("copy: %d bytes, %v", len(b), err)
	}
	cut := saveBootSector(disk, &Partition{Number: 3, Offset: 60 << 10, Length: 32 << 10}, dir)
	bad := saveBootSector(badSectors{}, p, dir)
	if cut == nil || bad == nil {
		t.Fatalf("unreadable boot sectors: %v, %v", cut, bad)
	}
	for _, c := range []struct {
		missing        error
		replaced, over bool
		warn, stop     bool
	}{
		{nil, true, false, false, false},
		{bad, true, false, false, true},
		{bad, true, true, true, false},
		{bad, false, false, true, false},
	} {
		w, stop := withoutCopy(c.missing, c.replaced, BootRepairOptions{WithoutCopy: c.over})
		if (w != "") != c.warn || (stop != nil) != c.stop {
			t.Errorf("%+v: warning %q, stop %v", c, w, stop)
		}
	}
}
