package vmware

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"path"
	"strings"
	"sync"
	"testing"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/runinfo"
)

// zeroFile reads as zeros (the simulator's disks are empty files).
type zeroFile struct{}

func (zeroFile) ReadAt(b []byte, _ int64) (int, error) {
	clear(b)
	return len(b), nil
}

// TestBackupLeavesOutIndependentAndExcludedDisks backs up a simulated VM
// with an independent disk and a disk the job excludes (#152): neither is
// read, both are recorded in the guest and the run log, the run has no
// warning for them, and a VM none of whose disks would be read is refused
// before its snapshot.
func TestBackupLeavesOutIndependentAndExcludedDisks(t *testing.T) {
	ctx := context.Background()
	model := simulator.ESX()
	defer model.Remove()
	if err := model.Create(); err != nil {
		t.Fatal(err)
	}
	model.Service.TLS = new(tls.Config)
	s := model.Service.NewServer()
	defer s.Close()
	pw, _ := s.URL.User.Password()
	c, err := Connect(ctx, Conn{Host: s.URL.Host, User: s.URL.User.Username(), Password: pw})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Logout()
	vms, err := c.VMs(ctx)
	if err != nil || len(vms) == 0 {
		t.Fatalf("VMs: %v %v", vms, err)
	}
	vm := vms[0]
	if err := c.powerOff(ctx, vm.MoID); err != nil {
		t.Fatal(err)
	}
	// Two more disks: scsi0:1 independent, scsi0:2 persistent.
	ov := object.NewVirtualMachine(c.vim, vm.Ref)
	for i, mode := range []types.VirtualDiskMode{types.VirtualDiskModeIndependent_persistent, types.VirtualDiskModePersistent} {
		devs, err := ov.Device(ctx)
		if err != nil {
			t.Fatal(err)
		}
		ctrl, err := devs.FindDiskController("scsi")
		if err != nil {
			t.Fatal(err)
		}
		d := devs.CreateDisk(ctrl, types.ManagedObjectReference{}, fmt.Sprintf("[LocalDS_0] %s/extra%d.vmdk", vm.Name, i))
		d.CapacityInKB = 1024
		d.Backing.(*types.VirtualDiskFlatVer2BackingInfo).DiskMode = string(mode)
		if err := ov.AddDevice(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	if vm, err = c.vm(ctx, vm.Ref); err != nil || len(vm.Disks) != 3 || !vm.Disks[1].Independent() || vm.Disks[2].Independent() {
		t.Fatalf("disks: %+v %v", vm.Disks, err)
	}

	// The inventory reports the disks for the job form.
	inv, err := c.Inventory(ctx, "esx")
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range inv.Guests {
		if g.VMID == vm.VMID && (len(g.Disks) != 3 || !g.Disks[1].Independent || g.Disks[2].File != vm.Disks[2].File || g.Disks[0].Key != "scsi0:0") {
			t.Errorf("inventory disks: %+v", g.Disks)
		}
	}

	var mu sync.Mutex
	var opened []string
	o := openFile
	t.Cleanup(func() { openFile = o })
	openFile = func(_ context.Context, _ *Client, p dsPath) io.ReaderAt {
		mu.Lock()
		opened = append(opened, path.Base(p.Path))
		mu.Unlock()
		return zeroFile{}
	}
	be, err := backend.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	var logs []string
	logf := func(msg string, kv ...any) { logs = append(logs, fmt.Sprint(append([]any{msg, " "}, kv...)...)) }

	// The job leaves out the system disk (as a data-disk-only job would);
	// the independent disk is left out by itself.
	sn, err := c.Backup(ctx, r, BackupOptions{VMIDs: []int{vm.VMID}, Log: logf, ExcludeDisks: []string{"disk1.vmdk"}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(opened, ",") != "extra1-flat.vmdk" {
		t.Errorf("files read: %v", opened)
	}
	g := sn.Guests[0]
	if len(g.Disks) != 1 || g.Disks[0].Key != "scsi0:2" {
		t.Errorf("disks in the backup: %+v", g.Disks)
	}
	if len(g.ExcludedDisks) != 2 || g.ExcludedDisks[0].Key != "scsi0:0" || g.ExcludedDisks[0].Reason != "" ||
		g.ExcludedDisks[1].Key != "scsi0:1" || g.ExcludedDisks[1].Reason != ReasonIndependent || !strings.HasSuffix(g.ExcludedDisks[1].Path, "extra0.vmdk") {
		t.Errorf("left out: %+v", g.ExcludedDisks)
	}
	// The first run that leaves the independent disk out warns once
	// (0.73 review M3); the excluded disk is no warning.
	if len(sn.Stats.Errors) != 1 || !strings.Contains(sn.Stats.Errors[0], "disk scsi0:1 ([LocalDS_0] "+vm.Name+"/extra0.vmdk) of VM "+vm.Name+" is independent and is not backed up") {
		t.Errorf("warnings: %v", sn.Stats.Errors)
	}
	all := strings.Join(logs, "\n")
	if !strings.Contains(all, "disk scsi0:1 (independent) not backed up: vSphere does not snapshot independent disks") || !strings.Contains(all, "disk scsi0:0 excluded by the job") {
		t.Errorf("run log: %s", all)
	}
	sum := string(runinfo.Guests(sn))
	if !strings.Contains(sum, `"independent":["[LocalDS_0] `+vm.Name+`/extra0.vmdk"]`) || !strings.Contains(sum, `"excluded":["[LocalDS_0] `+vm.Name+`/disk1.vmdk"]`) {
		t.Errorf("run details: %s", sum)
	}
	// The restore point is complete for what it holds.
	if _, err := r.LoadSnapshot(ctx, sn.ID.String()); err != nil {
		t.Errorf("load the backup: %v", err)
	}

	// The next run: the previous restore point recorded the disk as
	// independent, so only the run log notes it.
	logs = nil
	sn2, err := c.Backup(ctx, r, BackupOptions{VMIDs: []int{vm.VMID}, Log: logf, ExcludeDisks: []string{"disk1.vmdk"}})
	if err != nil {
		t.Fatal(err)
	}
	// What each backup added for the VM: the second found all of it stored.
	if a, b := sn.Guests[0].New, sn2.Guests[0].New; a == nil || b == nil {
		t.Error("the new data of the VM is not told")
	} else if *a == 0 || *a > sn.Stats.BytesStored || *b != 0 {
		t.Errorf("new data: %d of %d, then %d", *a, sn.Stats.BytesStored, *b)
	}
	if len(sn2.Stats.Errors) != 0 {
		t.Errorf("second run warns again: %v", sn2.Stats.Errors)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "disk scsi0:1 (independent) not backed up") {
		t.Errorf("second run log: %v", logs)
	}

	// Nothing left to read: the VM fails before a snapshot is taken.
	opened = nil
	_, err = c.Backup(ctx, r, BackupOptions{VMIDs: []int{vm.VMID}, Log: logf, ExcludeDisks: []string{"disk1.vmdk", "extra1.vmdk"}})
	if err == nil || !strings.Contains(err.Error(), "every disk of the VM is excluded by the job (Exclude disks) or independent") {
		t.Errorf("all disks left out: %v", err)
	}
	if vm, _ = c.vm(ctx, vm.Ref); vm.Snapshots || len(opened) != 0 {
		t.Errorf("snapshot %v, files read %v", vm.Snapshots, opened)
	}
}
