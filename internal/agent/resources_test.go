package agent

import (
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
)

func TestDiskMounts(t *testing.T) {
	mi := `22 1 8:2 / / rw,relatime shared:1 - ext4 /dev/sda2 rw
23 22 0:5 / /proc rw - proc proc rw
24 22 0:21 / /run rw - tmpfs tmpfs rw
25 22 8:1 / /boot/efi rw - vfat /dev/sda1 rw
26 22 7:0 / /snap/core/1 ro - squashfs /dev/loop0 ro
27 22 8:2 /var/lib/x /srv/bind rw - ext4 /dev/sda2 rw
28 22 0:40 / /var/lib/docker/overlay2/abc/merged rw - overlay overlay rw
29 22 0:41 / /mnt/nas rw - nfs4 nas:/export rw
30 22 0:42 / /data rw - autofs systemd-1 rw
31 30 8:17 / /data rw - xfs /dev/sdb1 rw
32 22 8:33 / /mnt/my\040disk rw - ext4 /dev/sdc1 rw
33 22 0:50 / /rpool/data rw - zfs rpool/data rw
34 22 0:51 / /home rw - btrfs /dev/sdd1 rw
`
	got := diskMounts(mi)
	want := []string{"/", "/boot/efi", "/data", "/mnt/my disk", "/rpool/data", "/home"}
	if !slices.Equal(got, want) {
		t.Errorf("diskMounts = %q, want %q", got, want)
	}
}

func TestMemInfo(t *testing.T) {
	total, avail := memInfo("MemTotal:       16314648 kB\nMemFree:  100 kB\nMemAvailable:    8157324 kB\n")
	if total != 16314648<<10 || avail != 8157324<<10 {
		t.Errorf("memInfo = %d, %d", total, avail)
	}
	if total, _ := memInfo("MemTotal: 99999999999999999999 kB\n"); total != 0 {
		t.Errorf("absurd value taken: %d", total)
	}
}

// The disks and memory go with a poll every few minutes, at most
// api.MaxAgentDisks of them, the root first.
func TestResourceReportInterval(t *testing.T) {
	calls := 0
	old := resourcesFunc
	t.Cleanup(func() { resourcesFunc = old })
	resourcesFunc = func() *api.AgentResources {
		calls++
		r := &api.AgentResources{MemTotal: 1}
		for i := range 40 {
			r.Disks = append(r.Disks, api.DiskSpace{Mount: fmt.Sprintf("/m%02d", i), Total: 10, Free: 5})
		}
		r.Disks = append(r.Disks, api.DiskSpace{Mount: "/", Total: 10, Free: 1})
		return r
	}
	a := &Agent{}
	r := a.resourceReport()
	if r == nil || len(r.Disks) != api.MaxAgentDisks || r.Disks[0].Mount != "/" {
		t.Fatalf("first report: %+v", r)
	}
	a.resourcesAt = time.Now()
	if r := a.resourceReport(); r != nil || calls != 1 {
		t.Errorf("report again within the interval: %v, %d calls", r, calls)
	}
	a.resourcesAt = time.Now().Add(-resourcesInterval)
	if r := a.resourceReport(); r == nil || calls != 2 {
		t.Errorf("no report after the interval (%d calls)", calls)
	}
}

// A collection that hangs (a dead network mount) does not hold up the poll
// and is not started a second time while it hangs.
func TestResourceReportHangs(t *testing.T) {
	release := make(chan struct{})
	var started atomic.Int32
	oldF, oldT := resourcesFunc, resourcesTimeout
	t.Cleanup(func() { close(release); resourcesFunc, resourcesTimeout = oldF, oldT })
	resourcesTimeout = 10 * time.Millisecond
	resourcesFunc = func() *api.AgentResources {
		started.Add(1)
		<-release
		return &api.AgentResources{}
	}
	a := &Agent{}
	if r := a.resourceReport(); r != nil {
		t.Fatal("report from a hanging collection")
	}
	if r := a.resourceReport(); r != nil || started.Load() != 1 {
		t.Errorf("started %d collections", started.Load())
	}
}

// The real collection of this system gives disks and memory.
func TestCollectResources(t *testing.T) {
	r := collectResources()
	if r == nil {
		t.Skip("no resources on this system")
	}
	if r.MemTotal == 0 { // disks may be none in a container (overlay root)
		t.Fatalf("resources: %+v", r)
	}
	for _, d := range r.Disks {
		if d.Mount == "" || d.Total == 0 || d.Free > d.Total {
			t.Errorf("disk %+v", d)
		}
	}
	if r.MemAvailable > r.MemTotal {
		t.Errorf("memory %d of %d available", r.MemAvailable, r.MemTotal)
	}
}
