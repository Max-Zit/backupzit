package vmware

import (
	"fmt"
	"strings"
	"testing"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/max-zit/backupzit/internal/repo"
)

func TestDiskExcluded(t *testing.T) {
	file := "[datastore1] SQL01/SQL01_1.vmdk"
	for _, c := range []struct {
		pats []string
		want bool
	}{
		{nil, false},
		{[]string{""}, false},
		{[]string{"[datastore1] SQL01/SQL01_1.vmdk"}, true},
		{[]string{"  [DATASTORE1]  sql01/sql01_1.VMDK "}, true},
		{[]string{"[datastore2] SQL01/SQL01_1.vmdk"}, false},
		{[]string{"[datastore1] SQL01/*_1.vmdk"}, true},
		{[]string{"SQL01/SQL01_1.vmdk"}, true},
		{[]string{"other/SQL01_1.vmdk"}, false},
		{[]string{"SQL01_1.vmdk"}, true},
		{[]string{"*_1.vmdk"}, true},
		{[]string{"*_2.vmdk"}, false},
		{[]string{"SQL01.vmdk"}, false},
		{[]string{"*-data.vhdx", `D:\VMs\SQL01\data.vhdx`}, false}, // Hyper-V entries
		{[]string{"[bad", "x", "*_1.vmdk"}, true},
	} {
		if got := DiskExcluded(c.pats, file); got != c.want {
			t.Errorf("DiskExcluded(%q) = %v, want %v", c.pats, got, c.want)
		}
	}
	if DiskExcluded([]string{"*"}, "not a datastore path") {
		t.Error("a file that is no datastore path matched")
	}
}

func TestDevicesDiskMode(t *testing.T) {
	persistent := flat("[ds1] web/web.vmdk", nil)
	persistent.DiskMode = string(types.VirtualDiskModePersistent)
	indep := flat("[ds1] web/web_1.vmdk", nil)
	indep.DiskMode = string(types.VirtualDiskModeIndependent_persistent)
	nonp := flat("[ds1] web/web_2.vmdk", nil)
	nonp.DiskMode = string(types.VirtualDiskModeIndependent_nonpersistent)
	d0, d1, d2 := diskDev(2000, persistent), diskDev(2001, indep), diskDev(2002, nonp)
	u1, u2 := int32(1), int32(2)
	d1.UnitNumber, d2.UnitNumber = &u1, &u2
	d1.DeviceInfo = &types.Description{Label: "Hard disk 2"}
	disks, _ := devices(object.VirtualDeviceList{
		&types.VirtualLsiLogicSASController{VirtualSCSIController: types.VirtualSCSIController{VirtualController: types.VirtualController{VirtualDevice: types.VirtualDevice{Key: 1000}}}},
		d0, d1, d2,
	})
	if len(disks) != 3 || disks[0].Independent() || !disks[1].Independent() || !disks[2].Independent() {
		t.Fatalf("disks: %+v", disks)
	}
	if disks[1].Label != "Hard disk 2" || disks[1].Mode != "independent_persistent" || disks[1].Key != "scsi0:1" {
		t.Errorf("disk 2: %+v", disks[1])
	}
}

func TestLeftOut(t *testing.T) {
	v := VM{Name: "sql", Disks: []Disk{
		{DevKey: 2000, Key: "scsi0:0", File: "[ds1] sql/sql.vmdk", Mode: "persistent", Capacity: 10},
		{DevKey: 2001, Key: "scsi0:1", File: "[ds1] sql/sql_1.vmdk", Mode: "independent_persistent", Capacity: 20},
		{DevKey: 2002, Key: "scsi0:2", File: "[ds1] sql/sql_2.vmdk", Mode: "persistent", Capacity: 40},
		{DevKey: 2003, Key: "scsi0:3", File: "[ds1] sql/sql_3-000001.vmdk", Base: "[ds1] sql/sql_3.vmdk", Delta: true, Capacity: 80},
	}}
	left := leftOut(v, []string{"sql_2.vmdk", "[ds1] sql/sql_3.vmdk", "sql_1.vmdk"})
	if len(left) != 3 || left[2001].Reason != ReasonIndependent || left[2002].Reason != "" || left[2003].Path != "[ds1] sql/sql_3.vmdk" {
		t.Fatalf("left out: %+v", left)
	}
	if err := checkLeftOut(v, left); err != nil {
		t.Errorf("a VM with a disk to back up refused: %v", err)
	}
	if n := backedUpSize(v, []string{"sql_2.vmdk"}); n != 10+80 {
		t.Errorf("size read: %d", n)
	}

	var logs []string
	g := &repo.Guest{}
	recordLeftOut(g, v, left, func(msg string, kv ...any) { logs = append(logs, fmt.Sprint(append([]any{msg}, kv...)...)) })
	if len(g.ExcludedDisks) != 3 || g.ExcludedDisks[0].Key != "scsi0:1" || g.ExcludedDisks[2].Key != "scsi0:3" {
		t.Fatalf("recorded: %+v", g.ExcludedDisks)
	}
	if !strings.Contains(logs[0], "disk scsi0:1 (independent) not backed up: vSphere does not snapshot independent disks") || !strings.Contains(logs[1], "disk scsi0:2 excluded by the job") {
		t.Errorf("run log: %q", logs)
	}

	// Nothing left to back up: refused before any snapshot, with the reason.
	onlyIndep := VM{Disks: []Disk{v.Disks[1]}}
	if err := checkLeftOut(onlyIndep, leftOut(onlyIndep, nil)); err == nil || !strings.Contains(err.Error(), "every disk of the VM is independent") {
		t.Errorf("all independent: %v", err)
	}
	if err := checkLeftOut(v, leftOut(v, []string{"*.vmdk"})); err == nil || !strings.Contains(err.Error(), "excluded by the job") {
		t.Errorf("all excluded: %v", err)
	}
	// Without exclusions only independent disks are left out.
	if left := leftOut(v, nil); len(left) != 1 || left[2001].Key != "scsi0:1" {
		t.Errorf("default: %+v", left)
	}
}

// A restored VM does not get the disks that are not in the backup; the
// notes say why (#152).
func TestDropMissingDisks(t *testing.T) {
	v := parseVMX([]byte(`scsi0:0.fileName = "sql.vmdk"
scsi0:1.fileName = "sql_1.vmdk"
scsi0:1.mode = "independent-persistent"
scsi0:2.fileName = "sql_2.vmdk"
scsi0:3.fileName = "/vmfs/volumes/ds2/old.vmdk"
ide1:0.fileName = "/iso/debian.iso"
`))
	g := &repo.Guest{Disks: []repo.GuestDisk{{Key: "scsi0:0"}}, ExcludedDisks: []repo.ExcludedDisk{
		{Key: "scsi0:1", Path: "[ds1] sql/sql_1.vmdk", Reason: ReasonIndependent},
		{Key: "scsi0:2", Path: "[ds1] sql/sql_2.vmdk"},
	}}
	notes := dropMissingDisks(v, g)
	if v.Get("scsi0:0.present") != "" || v.Get("scsi0:1.present") != "FALSE" || v.Get("scsi0:2.present") != "FALSE" || v.Get("scsi0:3.present") != "FALSE" || v.Get("ide1:0.present") != "" {
		t.Errorf("vmx: %s", v.Bytes())
	}
	all := strings.Join(notes, "\n")
	for _, want := range []string{"scsi0:1 (sql_1.vmdk) was not in the backup (an independent disk", "scsi0:2 (sql_2.vmdk) was not in the backup (excluded by the job)", "scsi0:3 (/vmfs/volumes/ds2/old.vmdk) was not in the backup and was removed"} {
		if !strings.Contains(all, want) {
			t.Errorf("notes lack %q: %s", want, all)
		}
	}
}
