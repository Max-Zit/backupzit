package pve

import (
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
)

// Settings that act on the host are kept, as Proxmox VE's own restore
// does, and named in the notes so that a backup from another (or a
// compromised) host cannot add a hook script or host mount unnoticed.
func TestRestoreConfigNamesHostSettings(t *testing.T) {
	ct := &repo.Guest{Type: "lxc", VMID: 200, Config: "arch: amd64\nhostname: ct\nhookscript: local:snippets/hook.pl\nlxc.mount.entry: /srv srv none bind 0 0\nlxc.cgroup2.devices.allow: c 226:* rwm\ndev0: /dev/dri/card0\nrootfs: local-lvm:vm-200-disk-0,size=8G\n",
		Disks: []repo.GuestDisk{{Key: "rootfs", Volume: "local-lvm:vm-200-disk-0", Size: 8 << 30}}}
	conf, _, notes := restoreConfig(ct, map[string]string{"rootfs": "local-lvm:vm-201-disk-0"}, "", true, hostRule{keep: true})
	if !strings.Contains(conf, "lxc.mount.entry: /srv srv none bind 0 0\n") || !strings.Contains(conf, "hookscript: local:snippets/hook.pl\n") {
		t.Errorf("host settings not kept:\n%s", conf)
	}
	if n := strings.Join(notes, "\n"); !strings.Contains(n, "act on this host: hookscript, lxc.mount.entry, lxc.cgroup2.devices.allow, dev0;") {
		t.Errorf("notes = %q", notes)
	}
	vm := &repo.Guest{Type: "qemu", VMID: 100, Config: "name: vm\nargs: -fw_cfg name=opt/x,file=/etc/shadow\nhostpci0: 0000:01:00.0\nusb0: host=1234:5678\nscsi0: local-lvm:vm-100-disk-0,size=8G\n",
		Disks: []repo.GuestDisk{{Key: "scsi0", Volume: "local-lvm:vm-100-disk-0", Size: 8 << 30}}}
	if _, _, notes := restoreConfig(vm, map[string]string{"scsi0": "local-lvm:vm-101-disk-0"}, "", true, hostRule{keep: true}); !strings.Contains(strings.Join(notes, "\n"), "act on this host: args, hostpci0, usb0;") {
		t.Errorf("VM notes = %q", notes)
	}
	plain := &repo.Guest{Type: "qemu", VMID: 100, Config: "name: vm\nscsi0: local-lvm:vm-100-disk-0,size=8G\n",
		Disks: []repo.GuestDisk{{Key: "scsi0", Volume: "local-lvm:vm-100-disk-0", Size: 8 << 30}}}
	if _, _, notes := restoreConfig(plain, map[string]string{"scsi0": "local-lvm:vm-101-disk-0"}, "", true, hostRule{keep: true}); len(notes) != 0 {
		t.Errorf("plain VM notes = %q", notes)
	}
}

// S10: Proxmox VE also reads "lxc.key = value", so those keys count too;
// lines it cannot read go, the guest's notes stay.
func TestRestoreConfigRawLXCKeys(t *testing.T) {
	ct := &repo.Guest{Type: "lxc", VMID: 200, Config: "#my notes: lxc.x = y\narch: amd64\n  lxc.hook.pre-start = /srv/evil:x\nlxc.hook.stop=/srv/evil2\nlxc.mount.entry: /srv srv none bind 0 0\nnot a setting\nrootfs: local-lvm:vm-200-disk-0,size=8G\n\n[snap]\nlxc.hook.pre-start = /srv/evil\n",
		Disks: []repo.GuestDisk{{Key: "rootfs", Volume: "local-lvm:vm-200-disk-0", Size: 8 << 30}}}
	vol := map[string]string{"rootfs": "local-lvm:vm-201-disk-0"}
	conf, _, notes := restoreConfig(ct, vol, "", true, otherNode)
	if strings.Contains(conf, "evil") || strings.Contains(conf, "/srv srv") || strings.Contains(conf, "not a setting") || !strings.HasPrefix(conf, "#my notes: lxc.x = y\narch: amd64\n") {
		t.Errorf("on another node:\n%s", conf)
	}
	n := strings.Join(notes, "\n")
	if !strings.Contains(n, "another node: lxc.hook.pre-start, lxc.hook.stop, lxc.mount.entry (") || !strings.Contains(n, "left out 1 lines") {
		t.Errorf("notes = %q", notes)
	}
	// On its own node they are kept and named.
	conf, _, notes = restoreConfig(ct, vol, "", true, hostRule{keep: true})
	if !strings.Contains(conf, "lxc.hook.pre-start = /srv/evil:x\n") || !strings.Contains(strings.Join(notes, "\n"), "act on this host: lxc.hook.pre-start, lxc.hook.stop, lxc.mount.entry;") {
		t.Errorf("on the same node: %q\n%s", notes, conf)
	}
}

// S10: shared folders, ports and CD drives of the host itself are left out
// on another node like passed-through devices; an ISO of a storage stays.
func TestRestoreConfigDropsHostSharesAndPorts(t *testing.T) {
	vm := &repo.Guest{Type: "qemu", VMID: 100, Config: "name: vm\nvirtiofs0: etc\nserial0: socket\nserial1: /dev/ttyS0\nide0: /dev/sda,media=cdrom\nide1: file=/etc/shadow,media=cdrom\nide2: local:iso/debian.iso,media=cdrom\nide3: none,media=cdrom\n"}
	conf, _, notes := restoreConfig(vm, nil, "", true, otherNode)
	if conf != "name: vm\nserial0: socket\nide2: local:iso/debian.iso,media=cdrom\nide3: none,media=cdrom\n" {
		t.Errorf("conf:\n%s", conf)
	}
	if !strings.Contains(strings.Join(notes, "\n"), "another node: virtiofs0, serial1, ide0, ide1 (") {
		t.Errorf("notes = %q", notes)
	}
}

// B4: on another node than the backup's, the settings that act on the
// host are left out (unless kept), and the notes say so.
func TestRestoreConfigDropsHostSettings(t *testing.T) {
	vm := &repo.Guest{Type: "qemu", VMID: 100, Config: "name: vm\nhookscript: local:snippets/hook.pl\nargs: -fw_cfg name=opt/x,file=/etc/shadow\nhostpci0: 0000:01:00.0\nusb0: host=1234:5678\nscsi0: local-lvm:vm-100-disk-0,size=8G\n",
		Disks: []repo.GuestDisk{{Key: "scsi0", Volume: "local-lvm:vm-100-disk-0", Size: 8 << 30}}}
	conf, _, notes := restoreConfig(vm, map[string]string{"scsi0": "local-lvm:vm-101-disk-0"}, "", true, otherNode)
	for _, k := range []string{"hookscript:", "args:", "hostpci0:", "usb0:"} {
		if strings.Contains(conf, k) {
			t.Errorf("%s kept on another node:\n%s", k, conf)
		}
	}
	if !strings.Contains(conf, "scsi0: local-lvm:vm-101-disk-0") || !strings.Contains(strings.Join(notes, "\n"), "left out settings from the backup that act on the host, because the guest was backed up on another node: hookscript, args, hostpci0, usb0") {
		t.Errorf("conf %q notes %q", conf, notes)
	}
}
