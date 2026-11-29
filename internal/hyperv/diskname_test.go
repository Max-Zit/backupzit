package hyperv

import (
	"strings"
	"testing"
)

// #97: a restored disk keeps its file name and its folder below the VM's
// folder; names from the backup that could put a file elsewhere, or mean
// something else to Windows or PowerShell, fall back to the old naming
// (nil) or to the file name alone.
func TestRestoredDiskPath(t *testing.T) {
	const csv = `C:\ClusterStorage\VMStore\VMs\Win-VM1`
	long := strings.Repeat("d", maxDiskName)
	for _, c := range []struct {
		name, vmPath, vmName, disk string
		want                       string // components joined by |, "" = nil
	}{
		// The issue's layout, with and without the VM's folder recorded.
		{"issue", csv, "Win-VM1", csv + `\Virtual Hard Disks\Win-VM1.vhdx`, "Virtual Hard Disks|Win-VM1.vhdx"},
		{"issue, old backup", "", "Win-VM1", csv + `\Virtual Hard Disks\Win-VM1.vhdx`, "Virtual Hard Disks|Win-VM1.vhdx"},
		{"case differs", strings.ToLower(csv), "WIN-VM1", csv + `\Virtual Hard Disks\Win-VM1.VHDX`, "Virtual Hard Disks|Win-VM1.vhdx"},
		{"in the VM's folder", csv, "Win-VM1", csv + `\Win-VM1.vhdx`, "Win-VM1.vhdx"},
		{"forward slashes", csv, "Win-VM1", `C:/ClusterStorage/VMStore/VMs/Win-VM1/Disks/a.vhdx`, "Disks|a.vhdx"},
		{"long path prefix", csv, "Win-VM1", `\\?\` + csv + `\Disks\a.vhdx`, "Disks|a.vhdx"},
		{"doubled backslash", csv, "Win-VM1", `C:\ClusterStorage\\VMStore\VMs\Win-VM1\\Disks\a.vhdx`, "Disks|a.vhdx"},
		{"share", `\\fs1\vms\Win-VM1`, "Win-VM1", `\\fs1\vms\Win-VM1\Disks\a.vhdx`, "Disks|a.vhdx"},
		{"share, long path prefix", `\\fs1\vms\Win-VM1`, "x", `\\?\UNC\fs1\vms\Win-VM1\Disks\a.vhdx`, "Disks|a.vhdx"},
		{"renamed VM", `D:\VMs\Test`, "Win-VM1", `D:\VMs\Test\Virtual Hard Disks\Test.vhdx`, "Virtual Hard Disks|Test.vhdx"},
		{"name is only a prefix", `D:\VMs\Win`, "x", `D:\VMs\Win-VM1\Disks\a.vhdx`, "a.vhdx"},
		{"nearest folder named like the VM", "", "Win-VM1", `D:\Win-VM1\Win-VM1\a.vhdx`, "a.vhdx"},
		{"other volume, folder named like the VM", `C:\VMs\Win-VM1`, "Win-VM1", `D:\Data\Win-VM1\Disks\a.vhdx`, "Disks|a.vhdx"},
		{"umlauts", "", "Prüf-VM", `D:\VMs\Prüf-VM\Virtuelle Festplatten\Prüf-VM.vhdx`, "Virtuelle Festplatten|Prüf-VM.vhdx"},
		// Outside the VM's folder: the file name only.
		{"default folders", `C:\ProgramData\Microsoft\Windows\Hyper-V`, "Win-VM1", `C:\ProgramData\Microsoft\Windows\Virtual Hard Disks\Win-VM1.vhdx`, "Win-VM1.vhdx"},
		// A VM in the host's default folder: its path is not recorded (lab test of 0.64,
		// where the host's default V:\Hyper-V also holds Virtual Hard Disks).
		{"host default folder, path not recorded", "", "hv-deb", `V:\Hyper-V\Virtual Hard Disks\hv-deb2\scsi0-0.vhdx`, "scsi0-0.vhdx"},
		{"VM folder is a volume", `D:\`, "x", `D:\Disks\VM1\a.vhdx`, "a.vhdx"},
		{"other share", `\\fs1\vms\Win-VM1`, "x", `\\fs2\vms\Win-VM1\Disks\a.vhdx`, "a.vhdx"},
		{"too deep", csv, "x", csv + `\a\b\c\d\a.vhdx`, "a.vhdx"},
		{"deep enough", csv, "x", csv + `\a\b\c\a.vhdx`, "a|b|c|a.vhdx"},
		{"too long", csv, "x", csv + `\` + long + `\` + long + `\a.vhdx`, "a.vhdx"},
		{"relative", "", "Win-VM1", `Win-VM1\Disks\a.vhdx`, "a.vhdx"},
		{"drive-relative", "", "Win-VM1", `C:Win-VM1\Disks\a.vhdx`, "a.vhdx"},
		{"rooted without drive", "", "Win-VM1", `\Win-VM1\Disks\a.vhdx`, "a.vhdx"},
		{"volume GUID path", "", "Win-VM1", `\\?\Volume{6c7b3f8a-1d2e-4f5a-8b9c-0123456789ab}\Win-VM1\a.vhdx`, "a.vhdx"},
		{"dot dot", csv, "Win-VM1", csv + `\..\..\..\Windows\System32\evil.vhdx`, "evil.vhdx"},
		{"dot", csv, "Win-VM1", csv + `\.\Disks\a.vhdx`, "a.vhdx"},
		{"folder with a stream", csv, "x", csv + `\Disks:evil\a.vhdx`, "a.vhdx"},
		{"device folder", csv, "x", csv + `\AUX\a.vhdx`, "a.vhdx"},
		{"folder with a trailing dot", csv, "x", csv + `\Disks.\a.vhdx`, "a.vhdx"},
		{"folder with a trailing space", csv, "x", csv + `\Disks \a.vhdx`, "a.vhdx"},
		{"folder with a wildcard", csv, "x", csv + `\Disks[1]\a.vhdx`, "a.vhdx"},
		{"folder with a short name", csv, "x", csv + `\VIRTUA~1\a.vhdx`, "a.vhdx"},
		// Other formats become VHDX.
		{"vhd", csv, "x", csv + `\Disks\old.vhd`, "Disks|old.vhdx"},
		{"checkpoint disk", csv, "x", csv + `\Virtual Hard Disks\Win-VM1_6C7B3F8A-1D2E-4F5A-8B9C-0123456789AB.avhdx`, "Virtual Hard Disks|Win-VM1.vhdx"},
		{"checkpoint disk, old format", csv, "x", csv + `\Win-VM1_6c7b3f8a-1d2e-4f5a-8b9c-0123456789ab.AVHD`, "Win-VM1.vhdx"},
		{"checkpoint disk without a GUID", csv, "x", csv + `\diff.avhdx`, "diff.vhdx"},
		// Unusable file names: the old naming.
		{"no path", csv, "x", "", ""},
		{"folder only", csv, "x", csv + `\`, ""},
		{"no extension", csv, "x", csv + `\disk`, ""},
		{"other extension", csv, "x", csv + `\disk.iso`, ""},
		{"double extension", csv, "x", csv + `\disk.vhdx.exe`, ""},
		{"extension only", csv, "x", csv + `\.vhdx`, ""},
		{"GUID only", csv, "x", csv + `\_6C7B3F8A-1D2E-4F5A-8B9C-0123456789AB.avhdx`, ""},
		{"dot dot as the name", csv, "x", csv + `\..`, ""},
		{"stream", csv, "x", csv + `\disk.vhdx:evil.vhdx`, ""},
		{"stream at the end", csv, "x", csv + `\disk.vhdx::$DATA`, ""},
		{"device", csv, "x", csv + `\CON.vhdx`, ""},
		{"device with space", csv, "x", csv + `\nul .vhdx`, ""},
		{"device COM", csv, "x", csv + `\com1.vhdx`, ""},
		{"device LPT superscript", csv, "x", csv + `\LPT¹.vhdx`, ""},
		{"device CONIN$", csv, "x", csv + `\conin$.vhdx`, ""},
		{"physical drive", "", "x", `\\.\PhysicalDrive0`, ""},
		{"wildcard", csv, "x", csv + `\disk[1].vhdx`, ""},
		{"star", csv, "x", csv + `\*.vhdx`, ""},
		{"backtick", csv, "x", csv + "\\disk`1.vhdx", ""},
		{"short name", csv, "x", csv + `\DISK~1.vhdx`, ""},
		{"quote", csv, "x", csv + `\a"b.vhdx`, ""},
		{"control character", csv, "x", csv + "\\a\x01b.vhdx", ""},
		{"NUL character", csv, "x", csv + "\\a\x00b.vhdx", ""},
		{"newline", csv, "x", csv + "\\a\nb.vhdx", ""},
		{"right-to-left override", csv, "x", csv + "\\a\u202excod.vhdx", ""},
		{"zero-width space", csv, "x", csv + "\\a\u200bb.vhdx", ""},
		{"invalid UTF-8", csv, "x", csv + "\\a\xffb.vhdx", ""},
		{"leading space", csv, "x", csv + `\ a.vhdx`, ""},
		{"stem with trailing dot", csv, "x", csv + `\a..vhdx`, ""},
		{"too long name", csv, "x", csv + `\` + long + `.vhdx`, ""},
		// Fine, if unusual.
		{"spaces, brackets, dots", csv, "x", csv + `\Disks\Win VM (old) v1.2.vhdx`, "Disks|Win VM (old) v1.2.vhdx"},
		{"typographic quote", csv, "x", csv + `\Stefan’s disk.vhdx`, "Stefan’s disk.vhdx"},
		{"dollar", csv, "x", csv + `\$disk.vhdx`, "$disk.vhdx"},
		{"name like COM10", csv, "x", csv + `\COM10.vhdx`, "COM10.vhdx"},
		{"name like CONSOLE", csv, "x", csv + `\console.vhdx`, "console.vhdx"},
	} {
		got := strings.Join(restoredDiskPath(c.vmPath, c.vmName, c.disk), "|")
		if got != c.want {
			t.Errorf("%s: restoredDiskPath(%q, %q, %q) = %q, want %q", c.name, c.vmPath, c.vmName, c.disk, got, c.want)
		}
	}
}

// Whatever the backup's metadata says, the result is a relative path of
// plain names: never a volume, separator, "..", stream or device.
func FuzzRestoredDiskPath(f *testing.F) {
	f.Add(`C:\VMs\Win-VM1`, "Win-VM1", `C:\VMs\Win-VM1\Virtual Hard Disks\Win-VM1.vhdx`)
	f.Add("", "x", `\\?\UNC\a\b\x\..\c.avhdx`)
	f.Fuzz(func(t *testing.T, vmPath, vmName, disk string) {
		rel := restoredDiskPath(vmPath, vmName, disk)
		if rel == nil {
			return
		}
		if len(rel) > maxDiskFolders+1 || !strings.HasSuffix(rel[len(rel)-1], ".vhdx") {
			t.Fatalf("%q", rel)
		}
		for _, n := range rel {
			if !safeWinName(n) || n == "." || n == ".." || strings.ContainsAny(n, `\/:`) {
				t.Fatalf("unsafe name %q in %q", n, rel)
			}
		}
	})
}
