package hyperv

import "testing"

func TestRestoredDiskKeepsItsFileName(t *testing.T) {
	for _, c := range []struct{ key, original, want string }{
		{"scsi0:0", `C:\ClusterStorage\VMStore\VMs\Win-VM1\Virtual Hard Disks\Win-VM1.vhdx`, "Win-VM1.vhdx"},
		{"scsi0:1", `D:\VMs\Data Disk.VHDX`, "Data Disk.vhdx"},
		// A VHD becomes a VHDX: the restore always writes VHDX.
		{"ide0:0", `E:\old\legacy.vhd`, "legacy.vhdx"},
		// A VM with checkpoints runs on a differencing disk: the base name counts.
		{"scsi0:0", `C:\VMs\Win-VM1\Virtual Hard Disks\Win-VM1_8C2D6E3F-1A2B-4C5D-9E8F-0123456789AB.avhdx`, "Win-VM1.vhdx"},
		{"scsi0:0", `\\filer\vms\Wïn-VM 2.vhdx`, "Wïn-VM 2.vhdx"},
		// Nothing usable: the controller location, as before.
		{"scsi0:2", "", "scsi0-2.vhdx"},
		{"scsi0:2", `C:\VMs\`, "scsi0-2.vhdx"},
		{"scsi1:3", `C:\VMs\..vhdx`, "scsi1-3.vhdx"},
		{"scsi0:0", `C:\VMs\CON.vhdx`, "scsi0-0.vhdx"},
		{"scsi0:0", `C:\VMs\LPT1.vhdx`, "scsi0-0.vhdx"},
		{"scsi0:0", "C:\\VMs\\bad\x01name.vhdx", "scsi0-0.vhdx"},
	} {
		if got := diskFileName(c.key, c.original); got != c.want {
			t.Errorf("diskFileName(%q, %q) = %q, want %q", c.key, c.original, got, c.want)
		}
	}
}
