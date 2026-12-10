package vmware

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/max-zit/backupzit/internal/repo"
)

func TestSpaceNeed(t *testing.T) {
	const g = 1 << 30
	for _, tc := range []struct {
		name          string
		data          []uint64
		api           bool
		capacity      uint64
		need, reserve uint64
	}{
		// Through the API the largest disk is there twice while it is
		// copied from the uploaded sparse file into the thin disk.
		{"api one disk", []uint64{3 * g}, true, 100 * g, 3*g + 3*g + 4*g, 4 * g},
		{"api two disks", []uint64{2 * g, 5 * g}, true, 100 * g, 7*g + 5*g + 4*g, 4 * g},
		{"ssh", []uint64{2 * g, 5 * g}, false, 100 * g, 7*g + 4*g, 4 * g},
		{"small datastore: 10 % reserve", []uint64{1 * g}, true, 20 * g, 2*g + 2*g, 2 * g},
		{"nothing", nil, true, 100 * g, 4 * g, 4 * g},
	} {
		need, reserve := spaceNeed(tc.data, tc.api, tc.capacity)
		if need != tc.need || reserve != tc.reserve {
			t.Errorf("%s: need %d reserve %d, want %d %d", tc.name, need, reserve, tc.need, tc.reserve)
		}
	}
}

func TestRestoreData(t *testing.T) {
	img := repo.DiskImage{Size: 8 << 30, Partitions: []repo.PartitionImage{{StoredBytes: 3 << 30}}}
	if n := restoreData(&img); n != 3<<30 {
		t.Errorf("data %d", n)
	}
	// Without a recorded amount, or with a forged one, the whole disk.
	for _, p := range []uint64{0, 9 << 30} {
		img.Partitions[0].StoredBytes = p
		if n := restoreData(&img); n != 8<<30 {
			t.Errorf("stored %d: data %d", p, n)
		}
	}
}

// fillDatastore leaves free bytes on the simulator's LocalDS_0 of 100 GiB
// and records the refreshes of its free space.
func fillDatastore(t *testing.T, sim *specSim, free int64) *int {
	t.Helper()
	ctx := context.Background()
	d, err := sim.c.find.Datastore(ctx, "LocalDS_0")
	if err != nil {
		t.Fatal(err)
	}
	sd := sim.model.Map().Get(d.Reference()).(*simulator.Datastore)
	sd.Summary.Capacity, sd.Summary.FreeSpace = 100<<30, free
	refreshed := new(int)
	old := refreshDatastore
	t.Cleanup(func() { refreshDatastore = old })
	refreshDatastore = func(_ context.Context, _ *Client, ref types.ManagedObjectReference) {
		if ref == d.Reference() {
			*refreshed++
		}
	}
	return refreshed
}

func dataSnapshot(sizes ...uint64) *repo.Snapshot {
	sn := &repo.Snapshot{}
	for _, s := range sizes {
		sn.Images = append(sn.Images, repo.DiskImage{Size: 8 << 30, Partitions: []repo.PartitionImage{{Length: 8 << 30, StoredBytes: s}}})
	}
	return sn
}

// A restore to another hypervisor that would fill the datastore is refused
// before anything is created; with room it goes ahead.
func TestRestoreSpecDatastoreSpace(t *testing.T) {
	ctx := context.Background()
	sim := newSpecSim(t, false)
	// 3 GiB of data: 3 + 3 (upload) + 4 (reserve) = 10 GiB needed.
	refreshed := fillDatastore(t, sim, 9<<30)
	_, err := sim.c.RestoreSpec(ctx, nil, dataSnapshot(3<<30), baseSpec(), SpecOptions{Name: "full", Datastore: "LocalDS_0"})
	if err == nil || !strings.Contains(err.Error(), "datastore LocalDS_0 has 9.0 GiB free: the restore needs about 10.0 GiB") {
		t.Fatalf("err %v", err)
	}
	if *refreshed == 0 {
		t.Error("free space not refreshed")
	}
	if sim.n != 0 {
		t.Errorf("%d disks written", sim.n)
	}
	if ok, _ := sim.c.folderExists(ctx, "LocalDS_0", "full"); ok {
		t.Error("folder created")
	}
	vms, _ := sim.c.VMs(ctx)
	for _, v := range vms {
		if v.Name == "full" {
			t.Error("VM created")
		}
	}
	fillDatastore(t, sim, 11<<30)
	if _, err := sim.c.RestoreSpec(ctx, nil, dataSnapshot(3<<30), baseSpec(), SpecOptions{Name: "room", Datastore: "LocalDS_0"}); err != nil {
		t.Fatal(err)
	}
	// Over SSH the data is written once: 3 + 4 GiB.
	sim.c.useAPI = false
	fillDatastore(t, sim, 7<<30)
	if err := sim.c.checkSpace(ctx, "LocalDS_0", []uint64{3 << 30}); err != nil {
		t.Errorf("ssh with 7 GiB free: %v", err)
	}
	fillDatastore(t, sim, 6<<30)
	if err := sim.c.checkSpace(ctx, "LocalDS_0", []uint64{3 << 30}); err == nil || strings.Contains(err.Error(), "twice") ||
		!strings.Contains(err.Error(), "needs about 7.0 GiB") {
		t.Errorf("ssh with 6 GiB free: %v", err)
	}
	if err := sim.c.checkSpace(ctx, "nope", []uint64{1}); err == nil || !strings.Contains(err.Error(), "datastore nope is not available") {
		t.Errorf("unknown datastore: %v", err)
	}
}

// The VMware restore checks the datastore too: as a new VM before its
// folder is made, in place before the VM is turned off.
func TestRestoreDatastoreSpace(t *testing.T) {
	ctx := context.Background()
	sim := newSpecSim(t, false)
	c := sim.c
	vms, err := c.VMs(ctx)
	if err != nil || len(vms) == 0 {
		t.Fatalf("vms %v", err)
	}
	var vm VM
	for _, v := range vms {
		if len(v.Disks) > 0 && v.Power == "poweredOn" && strings.HasPrefix(v.VMX, "[LocalDS_0]") {
			vm = v
		}
	}
	if vm.UUID == "" {
		t.Skip("the simulator has no running VM with a disk on LocalDS_0")
	}
	cfg, _ := json.Marshal(guestConfig{VM: vm, VMX: "displayName = \"x\"\n"})
	sn := dataSnapshot(3 << 30)
	sn.Guests = []repo.Guest{{Platform: "vmware", VMID: 7, ID: vm.UUID, Name: vm.Name, Config: string(cfg),
		Disks: []repo.GuestDisk{{Key: vm.Disks[0].Key, Image: 0, Size: 8 << 30}}}}
	fillDatastore(t, sim, 9<<30)
	const want = "datastore LocalDS_0 has 9.0 GiB free"
	if _, err := c.Restore(ctx, nil, sn, RestoreOptions{VMID: 7, AsNew: true, Name: "copy"}); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("as new: %v", err)
	}
	if ok, _ := c.folderExists(ctx, "LocalDS_0", "copy"); ok {
		t.Error("folder created")
	}
	if _, err := c.Restore(ctx, nil, sn, RestoreOptions{VMID: 7, Overwrite: true}); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("in place: %v", err)
	}
	if v, err := c.vm(ctx, vm.Ref); err != nil || v.Power != "poweredOn" {
		t.Errorf("the VM was touched: %s %v", v.Power, err)
	}
}
