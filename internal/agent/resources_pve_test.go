package agent

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/pve"
)

// #163: on a Proxmox VE host with ZFS the containers' datasets, their
// mounted root file systems and pmxcfs are not disks of the host; the
// host's real disks remain, also FUSE disks that name themselves.
func TestDiskMountsPVE(t *testing.T) {
	var b strings.Builder
	b.WriteString(`21 98 0:20 / /sys rw,nosuid,nodev,noexec,relatime shared:7 - sysfs sysfs rw
22 98 0:21 / /proc rw,nosuid,nodev,noexec,relatime shared:13 - proc proc rw
23 98 0:5 / /dev rw,nosuid,relatime shared:2 - devtmpfs udev rw,size=32857644k,nr_inodes=8214411,mode=755,inode64
25 98 0:23 / /run rw,nosuid,nodev,noexec,relatime shared:5 - tmpfs tmpfs rw,size=6578488k,mode=755,inode64
98 1 0:24 / / rw,relatime shared:1 - zfs rpool/ROOT/pve-1 rw,xattr,noacl,casesensitive
99 98 8:2 / /boot/efi rw,relatime shared:31 - vfat /dev/sda2 rw,fmask=0022,dmask=0022,codepage=437,iocharset=iso8859-1,shortname=mixed,errors=remount-ro
100 98 0:45 / /var/lib/lxcfs rw,nosuid,nodev,relatime shared:33 - fuse.lxcfs lxcfs rw,user_id=0,group_id=0,allow_other
101 98 0:46 / /rpool rw,relatime shared:34 - zfs rpool rw,xattr,noacl,casesensitive
102 101 0:47 / /rpool/data rw,relatime shared:35 - zfs rpool/data rw,xattr,noacl,casesensitive
103 101 0:48 / /rpool/ROOT rw,relatime shared:36 - zfs rpool/ROOT rw,xattr,noacl,casesensitive
104 98 0:49 / /etc/pve rw,nosuid,nodev,relatime shared:37 - fuse /dev/fuse rw,user_id=0,group_id=0,default_permissions,allow_other
105 98 0:50 / /tank rw,relatime shared:38 - zfs tank rw,xattr,noacl,casesensitive
106 105 0:51 / /tank/backup rw,relatime shared:39 - zfs tank/backup rw,xattr,noacl,casesensitive
107 98 8:17 / /mnt/usb rw,relatime shared:40 - fuseblk /dev/sdb1 rw,user_id=0,group_id=0,allow_other,blksize=4096
108 98 0:52 / /srv/pool rw,relatime shared:41 - fuse.mergerfs disk1:disk2 rw,user_id=0,group_id=0,allow_other
109 98 0:53 / /var/lib/lxc/120/rootfs rw,relatime shared:42 - ext4 /dev/mapper/pve-vm--120--disk--0 rw
110 102 0:54 / /rpool/data/basevol-900-disk-0 rw,relatime shared:43 - zfs rpool/data/basevol-900-disk-0 rw,xattr,posixacl,casesensitive
111 110 0:55 / /rpool/data/basevol-900-disk-0/subvol-901-disk-0 rw,relatime shared:44 - zfs rpool/data/basevol-900-disk-0/subvol-901-disk-0 rw,xattr,posixacl,casesensitive
`)
	for i := range 45 {
		fmt.Fprintf(&b, "%d 102 0:%d / /rpool/data/subvol-%d-disk-%d rw,relatime shared:%d - zfs rpool/data/subvol-%d-disk-%d rw,xattr,posixacl,casesensitive\n",
			200+i, 100+i, 100+i, i%2, 100+i, 100+i, i%2)
	}
	got := diskMounts(b.String())
	want := []string{"/", "/boot/efi", "/rpool", "/rpool/data", "/rpool/ROOT", "/tank", "/tank/backup", "/mnt/usb", "/srv/pool"}
	if !slices.Equal(got, want) {
		t.Errorf("diskMounts = %q, want %q", got, want)
	}
}

// #163: the active storages of a Proxmox VE host that have a size go with
// the report, at most api.MaxAgentStorages, sorted by name.
func TestStorageSpaces(t *testing.T) {
	sts := []pve.StorageStatus{
		{Name: "local", Type: "dir", Status: "active", Total: 72 << 30, Avail: 59 << 30},
		{Name: "nas", Type: "nfs", Status: "inactive"},
		{Name: "off", Type: "dir", Status: "disabled", Total: 1 << 30, Avail: 1 << 30},
		{Name: "empty", Type: "lvmthin", Status: "active"},
		{Name: "bad", Type: "dir", Status: "active", Total: 10, Avail: 20},
	}
	got := storageSpaces(sts)
	want := []api.StorageSpace{{Name: "local", Type: "dir", Total: 72 << 30, Free: 59 << 30}, {Name: "bad", Type: "dir", Total: 10, Free: 10}}
	if !slices.Equal(got, want) {
		t.Errorf("storageSpaces = %+v", got)
	}
	var many []pve.StorageStatus
	for i := range 40 {
		many = append(many, pve.StorageStatus{Name: fmt.Sprintf("s%02d", 39-i), Type: "dir", Status: "active", Total: 2, Avail: 1})
	}
	r := boundResources(&api.AgentResources{Storages: storageSpaces(many)})
	if len(r.Storages) != api.MaxAgentStorages || r.Storages[0].Name != "s08" {
		t.Errorf("%d storages, first %+v", len(r.Storages), r.Storages[0])
	}
}

// #163: pvesm runs only on a Proxmox VE host and not in user mode; one that
// does not answer in time costs the storages only.
func TestCollectPVEStorages(t *testing.T) {
	oldHost, oldF, oldT, oldUser := pveHost, pveStoragesFunc, pveStoragesTimeout, userMode
	t.Cleanup(func() { pveHost, pveStoragesFunc, pveStoragesTimeout, userMode = oldHost, oldF, oldT, oldUser })
	calls := 0
	host := false
	pveHost = func() bool { return host }
	pveStoragesFunc = func(context.Context) ([]pve.StorageStatus, error) {
		calls++
		return []pve.StorageStatus{{Name: "local-lvm", Type: "lvmthin", Status: "active", Total: 141 << 30, Avail: 141 << 30}}, nil
	}
	if s := collectPVEStorages(); s != nil || calls != 0 {
		t.Errorf("not a PVE host: %+v, %d calls", s, calls)
	}
	host = true
	if s := collectPVEStorages(); len(s) != 1 || s[0].Name != "local-lvm" || s[0].Free != 141<<30 {
		t.Errorf("storages %+v", s)
	}
	userMode = true
	if s := collectPVEStorages(); s != nil || calls != 1 {
		t.Errorf("user mode ran pvesm: %+v, %d calls", s, calls)
	}
	userMode = false
	pveStoragesTimeout = 10 * time.Millisecond
	release := make(chan struct{})
	defer close(release)
	pveStoragesFunc = func(context.Context) ([]pve.StorageStatus, error) {
		<-release // ignores its context, like a child holding the output
		return nil, nil
	}
	start := time.Now()
	if s := collectPVEStorages(); s != nil || time.Since(start) > 5*time.Second {
		t.Errorf("hanging pvesm: %+v after %v", s, time.Since(start))
	}
}

// 0.77 T2: while one pvesm still hangs (dead NFS storage), later rounds start
// no further one and report the last list, so hung processes do not pile up.
func TestCollectPVEStoragesOneAtATime(t *testing.T) {
	waitPVEIdle(t) // a hanging call of an earlier test may still be returning
	oldHost, oldF, oldT, oldUser := pveHost, pveStoragesFunc, pveStoragesTimeout, userMode
	t.Cleanup(func() { pveHost, pveStoragesFunc, pveStoragesTimeout, userMode = oldHost, oldF, oldT, oldUser })
	pveHost, userMode = func() bool { return true }, false
	pveStoragesTimeout = 10 * time.Millisecond
	var calls atomic.Int32
	pveStoragesFunc = func(context.Context) ([]pve.StorageStatus, error) {
		calls.Add(1)
		return []pve.StorageStatus{{Name: "local", Type: "dir", Status: "active", Total: 10 << 30, Avail: 5 << 30}}, nil
	}
	if s := collectPVEStorages(); len(s) != 1 {
		t.Fatalf("first round: %+v", s)
	}
	release := make(chan struct{})
	pveStoragesFunc = func(context.Context) ([]pve.StorageStatus, error) {
		calls.Add(1)
		<-release
		return nil, nil
	}
	if s := collectPVEStorages(); s != nil {
		t.Errorf("hanging round: %+v", s)
	}
	for range 3 {
		if s := collectPVEStorages(); len(s) != 1 || s[0].Name != "local" {
			t.Errorf("round while pvesm hangs: %+v, want the last list", s)
		}
	}
	if n := calls.Load(); n != 2 {
		t.Errorf("%d pvesm calls, want 2 (no new one while one hangs)", n)
	}
	close(release)
	waitPVEIdle(t)
}

func waitPVEIdle(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for pveStoragesBusy.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if pveStoragesBusy.Load() {
		t.Fatal("pvesm call still busy after it returned")
	}
}
