package hyperv

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func setPS(t *testing.T, f func(context.Context, string) ([]byte, error)) {
	t.Helper()
	old, oldSize := ps, diskFileSize
	ps = f
	t.Cleanup(func() { ps, diskFileSize = old, oldSize })
}

// The inventory reads each disk once and asks PowerShell only for the ones
// the Virtual Disk API cannot open (#197).
func TestInventoryVMs(t *testing.T) {
	calls := 0
	setPS(t, func(_ context.Context, script string) ([]byte, error) {
		calls++
		if script == psInventory {
			return []byte(`[{"id":"A","name":"web","state":"Running","memory":1024,"clustered":false,"disks":["C:\\VMs\\a.vhdx","C:\\VMs\\it's.vhdx"]},` +
				`{"id":"B","name":"db","state":"Off","memory":2048,"clustered":true,"disks":["c:\\vms\\A.VHDX","Disk 2 100 GB"]},{"id":"C","name":"none","state":"Off","memory":1,"clustered":false,"disks":[]}]`), nil
		}
		if !strings.Contains(script, `'C:\VMs\it''s.vhdx'`) || strings.Contains(script, "Disk 2") || strings.Contains(script, "a.vhdx") {
			t.Errorf("asked for other disks: %s", script)
		}
		return []byte(`[{"path":"C:\\VMs\\it's.vhdx","size":7}]`), nil
	})
	opened := map[string]int{}
	diskFileSize = func(p string) (uint64, error) {
		opened[strings.ToLower(p)]++
		if strings.EqualFold(p, `C:\VMs\a.vhdx`) {
			return 100, nil
		}
		return 0, errors.New("in use")
	}
	vms, err := inventoryVMs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(vms) != 3 || vms[0].size != 107 || vms[1].size != 100 || vms[2].size != 0 || !vms[1].Clustered {
		t.Fatalf("got %+v", vms)
	}
	if calls != 2 || opened[`c:\vms\a.vhdx`] != 1 {
		t.Errorf("%d PowerShell calls, disks opened %v", calls, opened)
	}
}

// A failed size query leaves the list usable.
func TestInventoryWithoutSizes(t *testing.T) {
	setPS(t, func(_ context.Context, script string) ([]byte, error) {
		if script == psInventory {
			return []byte(`[{"id":"A","name":"web","disks":["C:\\a.vhdx"]}]`), nil
		}
		return nil, errors.New("no")
	})
	diskFileSize = func(string) (uint64, error) { return 0, errors.New("no") }
	if vms, err := inventoryVMs(context.Background()); err != nil || len(vms) != 1 || vms[0].size != 0 {
		t.Fatalf("%+v %v", vms, err)
	}
}

// A script stopped by the time limit says so, not "exit status 1".
func TestPSTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := ps(ctx, "Start-Sleep 60")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
}

// The light list agrees with the full description on a real host. Only
// reads; run with BACKUPZIT_TEST_HYPERV_INVENTORY=1 on a Hyper-V host.
func TestInventoryNative(t *testing.T) {
	if os.Getenv("BACKUPZIT_TEST_HYPERV_INVENTORY") == "" {
		t.Skip("BACKUPZIT_TEST_HYPERV_INVENTORY not set")
	}
	ctx := context.Background()
	t0 := time.Now()
	light, err := inventoryVMs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t1 := time.Now()
	full, err := listVMs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d VMs: light list %s, full description %s", len(light), t1.Sub(t0).Round(time.Millisecond), time.Since(t1).Round(time.Millisecond))
	if len(light) != len(full) {
		t.Fatalf("%d VMs, full description has %d", len(light), len(full))
	}
	by := map[string]vmInfo{}
	for _, v := range full {
		by[v.ID] = v
	}
	for _, l := range light {
		f, ok := by[l.ID]
		if !ok || l.Name != f.Name || l.State != f.State || l.Memory != f.Memory || l.Clustered != f.Clustered || len(l.Disks) != len(f.Disks) || l.size != f.DiskSize {
			t.Errorf("light %+v\nfull %+v", l, f)
		}
		for _, d := range l.Disks {
			if n, err := diskFileSize(d); err != nil || n == 0 {
				t.Logf("Virtual Disk API: disk of %s: %d %v (PowerShell is asked)", l.Name, n, err)
			}
		}
	}
}
