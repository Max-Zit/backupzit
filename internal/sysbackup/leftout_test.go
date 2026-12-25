package sysbackup

import (
	"slices"
	"strings"
	"testing"
)

const testMountinfo = `22 1 8:2 / / rw - ext4 /dev/sda2 rw
23 22 8:1 / /boot/efi rw - vfat /dev/sda1 rw
24 22 0:5 / /proc rw - proc proc rw
25 22 0:40 / /tank rw - zfs tank rw
26 25 0:41 / /tank/vm\040disks rw - zfs tank/vm rw
27 22 8:17 / /data/win rw - ntfs3 /dev/sdb1 rw
28 22 8:2 /srv/x /export rw - ext4 /dev/sda2 rw
29 22 7:1 / /snap/core/1 ro - squashfs /dev/loop1 ro
30 22 8:33 / /media/usb rw - exfat /dev/sdc1 rw
31 22 0:50 / /var/lib/docker/zfs/graph/abc rw - zfs tank/docker/abc rw
32 22 9:0 / /raid rw - ext4 /dev/md0 rw
33 22 0:60 / /mnt/nas rw - nfs4 nas:/x rw
34 22 8:2 / /again rw - ext4 /dev/sda2 rw
`

func TestLeftOutMounts(t *testing.T) {
	paths := []string{"/", "/boot/efi"}
	want := []string{"/data/win (ntfs3)", "/raid (ext4)", "/tank (zfs)", "/tank/vm disks (zfs)"}
	if got := leftOutMounts(testMountinfo, paths, nil, ""); !slices.Equal(got, want) {
		t.Errorf("left out %q, want %q", got, want)
	}
	if got := leftOutMounts(testMountinfo, paths, []string{"*.tmp", "/tank", "/data/*", "/raid/"}, ""); len(got) != 0 {
		t.Errorf("excluded folders are listed: %q", got)
	}
	// What the backup leaves out by name or pattern, and the backup disk.
	if got := leftOutMounts(testMountinfo, paths, []string{"tank", "/dat*"}, "/raid/backups/pc_1"); len(got) != 0 {
		t.Errorf("listed although excluded or the storage: %q", got)
	}
	if got := leftOutMounts(testMountinfo, append(paths, "/raid"), []string{"/tank", "/data"}, ""); len(got) != 0 {
		t.Errorf("a covered file system is listed: %q", got)
	}
	if s := leftOutText(want); !strings.Contains(s, "/tank (zfs)") || leftOutText(nil) != "" {
		t.Error(s)
	}
	if s := leftOutText([]string{"a", "b", "c", "d", "e", "f", "g"}); !strings.Contains(s, "and 2 more") {
		t.Error(s)
	}
}
